// Package watcher follows one printer through its driver and tells the
// server: each job's start and end (through the outbox, so nothing is lost),
// its live progress, and what its slots hold. One Watcher runs per printer
// in the daemon; it is the daemon's Worker for that printer.
package watcher

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/telemetry"
	"github.com/layerdeck/cli/internal/termsafe"
)

const (
	// debounce is the quiet after a tray change before a sync: loading a
	// spool flaps for 5-15 s.
	debounce = 20 * time.Second
	// heartbeat is the longest time between syncs, so a choice made on the
	// website reaches the printer's messages.
	heartbeat = 5 * time.Minute
	// tick is how often the watcher looks at its timers.
	tick = time.Second
	// retryDelay is the wait after a send that failed for a passing reason.
	retryDelay = 30 * time.Second
	// rejectedDelay is the wait after the server refused the token.
	rejectedDelay = 5 * time.Minute
	// defaultRetryAfter is the wait after a 429 with no Retry-After.
	defaultRetryAfter = 60 * time.Second
	// filePoll is how often a watcher stuck on its access code or its CA
	// file reads them again: access_code_file and ca_file may be fixed in
	// place, without a settings change.
	filePoll = 5 * time.Second
)

// States a watcher reports to the daemon. Connected is the healthy one;
// doctor shows any other as a warning.
const (
	StateConnecting         = "connecting"
	StateConnected          = "connected"
	StateNoAddress          = "no_address"
	StateNoAccessCode       = "no_access_code"
	StateNotTrusted         = "not_trusted"
	StateCertificateChanged = "certificate_changed"
	StateAccessRefused      = "access_refused"
	StateCAFile             = "ca_file"
	StateWrongPrinter       = "wrong_printer"
	StateArchived           = "archived"
)

// errArchived: the server says the printer was archived on the website.
var errArchived = errors.New("the printer was archived on the website")

// Deps is what every watcher shares.
type Deps struct {
	Client *api.Client
	Store  *outbox.Store
	// Settings reads the server and token afresh, so a relink takes effect
	// at once.
	Settings func() (server, token string)
	// Wake asks the outbox's loop to send now. Nil sends nothing early.
	Wake func()
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// Host and Instance go in every tray report's "bridge": this computer
	// and this run, so the website can count who watches a printer.
	Host, Instance string
	// NoPreviews turns off reading each job's plate preview
	// ("ams_preview": false).
	NoPreviews bool
	// Heard is what printers announced, and Book the addresses where they
	// proved themselves before. Nil for none.
	Heard *Announcements
	Book  *addrbook.Book
	// Record adds a job's end to the local history (history.Append, which
	// the daemon wraps to log a failure). Nil records nothing.
	Record func(history.Entry)
	// LocalPreview reads a job's preview and grams from the local slicer's
	// temp cache when the printer has no 3MF over FTPS. Nil turns it off.
	LocalPreview func(ctx context.Context, job driver.Job) (driver.Preview, error)
}

// NewInstance is a fresh id for one run of the daemon, for Deps.Instance:
// 12 hex digits, as Python's INSTANCE.
func NewInstance() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Watcher follows one printer. Run may be called again after it returns:
// what the tracker remembers stays, so a job is never reported twice.
type Watcher struct {
	drv     driver.Driver
	printer config.Printer
	deps    Deps

	tracker Tracker
	pending []JobEvent  // events not yet saved in the outbox
	holding atomic.Bool // pending is not empty, for Holding (holding.go)
	// previews fetches each job's plate preview and keeps it until it is
	// saved; like the tracker, it outlives a session. previewer is the
	// open session's, nil while none is open or previews are off.
	previews *previewFetcher
	// frames keeps each job's growth frames, read with its preview, until
	// they are saved.
	frames    *previewFetcher
	previewer driver.Previewer
	pacer     pacer
	mu        sync.Mutex // pacer, between the loop and the progress sender

	emptied   map[int]bool
	trays     driver.TrayReport
	changed   bool      // a tray changed since the last sync
	changedAt time.Time // when the watcher saw the last tray change
	lastSync  time.Time
	syncHold  time.Time
	sendHold  time.Time
	lastJob   driver.Job
	// firmware is the firmware version the last event gave, "" for none.
	firmware string
	// address is where the open session connected, "" while none is open.
	address string
	// tried is why each address of the last round of connect failed, by
	// addressKey.
	tried map[string]error
	// loads holds finished filament loads through their settle time;
	// inJob is whether the last event said a job may hold the printer.
	loads loadSettler
	inJob bool
	// lastServer is the server Settings gave last, kept for the outbox
	// while it gives none (a config that cannot be read): a job event is
	// still saved, so a daemon stopped meanwhile does not lose it. The
	// event loop's only.
	lastServer string
	tick       time.Duration // how often the timers are read; tests shorten it

	// filesSum is a digest of the access code and the CA file as last read,
	// or of why they could not be read. The code itself is never kept.
	filesSum [sha256.Size]byte
	filePoll time.Duration // how often stuck files are read again; tests shorten it

	// live is the job and the slots for status.get, set by the event loop
	// and read by the daemon's status (Live).
	liveMu    sync.Mutex
	liveJob   *control.Job
	liveSlots []control.Slot
}

// New makes the watcher of one printer.
func New(drv driver.Driver, p config.Printer, d Deps) *Watcher {
	if d.Now == nil {
		d.Now = time.Now
	}
	w := &Watcher{
		drv: drv, printer: p, deps: d, emptied: map[int]bool{}, tick: tick, filePoll: filePoll,
		previews: newPreviewFetcher(p.Serial), frames: newPreviewFetcher(p.Serial),
	}
	w.frames.what = "growth frames"
	w.previews.fetched = func(key string, got driver.Preview) {
		if b := framesBody(got.Frames, got.Match, got.GCodeHash); b != nil {
			w.frames.put(key, b)
		}
	}
	return w
}

// Name is "printer/<serial>", unique among the daemon's workers.
func (w *Watcher) Name() string { return "printer/" + w.printer.Serial }

// Fingerprint changes when the printer's settings change, or previews are
// turned on or off, which restarts the watcher. The name is left out: the
// account merge writes a rename on the website into the config, and a
// rename must not cut a connection. It is a hash: the settings hold the
// access code.
func (w *Watcher) Fingerprint() string {
	p := w.printer
	p.Name = ""
	data, _ := json.Marshal(p)
	head := w.drv.Family() + "\n"
	if w.deps.NoPreviews {
		head += "no previews\n"
	}
	sum := sha256.Sum256(append([]byte(head), data...))
	return hex.EncodeToString(sum[:])
}

// Run follows the printer until ctx ends. A connection that fails returns
// its error, and the daemon starts Run again after a backoff. A problem only
// a person can fix (no address, an untrusted or changed certificate, a CA
// file that cannot be used, another printer at the address, a refused
// access code, an archived printer) is reported and Run waits for ctx: a
// settings change restarts it. A missing or refused access code, or a CA
// file that cannot be used, also ends the wait when what access_code_file
// or ca_file holds changes, as the fix may be made in that file, which the
// settings only name. A printer with no address at all, or one whose
// configured address answers with another certificate or as another
// printer, also wakes when it announces itself from an address not tried
// yet: it may have moved. Run ends the preview fetches it started before
// it returns: their context is ctx, and it waits for them.
func (w *Watcher) Run(ctx context.Context, report func(state, detail string)) error {
	defer w.previews.wait()
	for {
		p, err := w.driverPrinter()
		if err == nil {
			var sess driver.Session
			sess, err = w.connect(ctx, p, report)
			if err == nil {
				err = w.follow(ctx, sess)
				_ = sess.Close()
				w.address = ""
				if errors.Is(err, driver.ErrResnapshot) {
					continue
				}
			}
		}
		if ctx.Err() != nil {
			return nil
		}
		if state, detail, stuck := w.stuck(err); stuck {
			if wakesOnAnnouncement(state) {
				if address, ok := w.untried(); ok {
					logx.Infof("%s: the printer announced itself at %s; trying it there", w.printer.Serial, address)
					continue
				}
			}
			logx.Warnf("%s", detail)
			report(state, detail)
			if wakesOnFiles(state) && w.filesChange(ctx) {
				logx.Infof("%s: the access code or the CA file changed; connecting again", w.printer.Serial)
				continue
			}
			if wakesOnAnnouncement(state) {
				if address, ok := w.announces(ctx); ok {
					logx.Infof("%s: the printer announced itself at %s; trying it there", w.printer.Serial, address)
					continue
				}
			}
			<-ctx.Done()
			return nil
		}
		return err
	}
}

// candidate is an address to try the printer at, where it came from, for
// the log, and whether it is the configured address (written the same way
// or not).
type candidate struct {
	address, from string
	configured    bool
}

// addresses is where to try the printer, in order and without repeats: the
// address it announced within the last hour, the one where it proved
// itself before, and the configured one. Addresses are compared as IP
// addresses (sameAddress).
func (w *Watcher) addresses() []candidate {
	var out []candidate
	add := func(address, from string, configured bool) {
		if address == "" {
			return
		}
		if i := slices.IndexFunc(out, func(c candidate) bool { return sameAddress(c.address, address) }); i >= 0 {
			out[i].configured = out[i].configured || configured
			return
		}
		out = append(out, candidate{address: address, from: from, configured: configured})
	}
	if f, _, ok := w.deps.Heard.Fresh(w.printer.Serial, w.deps.Now()); ok {
		add(f.Address, "the address it announced", false)
	}
	add(w.deps.Book.Get(w.printer.Serial), "where it was found before", false)
	add(w.printer.IP, "its configured address", true)
	return out
}

// sameAddress is true when a and b name one address: equal as IP
// addresses (an IPv4-mapped IPv6 one as its IPv4 one, sameIP), or, when
// neither is one, equal host names without regard to case.
func sameAddress(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return addressKey(a) == addressKey(b)
}

// addressKey is an address in one spelling: an IP address as netip writes
// it, else the host name in lower case, marked so it never equals an IP.
func addressKey(address string) string {
	if ip, ok := canonicalIP(address); ok {
		return ip.String()
	}
	return "host " + strings.ToLower(address)
}

// canonicalIP reads an IP address. An IPv4 address may write a part with
// leading zeros when that part reads the same in decimal and in octal
// (192.168.001.110): getaddrinfo reads such a part as octal, a person as
// decimal, and 010 is 8 to one and 10 to the other, so it is not read.
func canonicalIP(address string) (netip.Addr, bool) {
	if ip, err := netip.ParseAddr(address); err == nil {
		return ip.Unmap(), true
	}
	parts := strings.Split(address, ".")
	if len(parts) != 4 {
		return netip.Addr{}, false
	}
	var b [4]byte
	for i, part := range parts {
		trimmed := strings.TrimLeft(part, "0")
		switch {
		case part == "" || len(part) > 3 || strings.Trim(part, "0123456789") != "":
			return netip.Addr{}, false
		case trimmed == "":
			b[i] = 0
		case len(trimmed) != len(part) && (len(trimmed) > 1 || trimmed[0] > '7'):
			return netip.Addr{}, false
		default:
			n, err := strconv.Atoi(trimmed)
			if err != nil || n > 255 {
				return netip.Addr{}, false
			}
			b[i] = byte(n)
		}
	}
	return netip.AddrFrom4(b), true
}

// connect opens a session at the first address that works. Anything on
// the network can announce any serial, so an address other than the
// configured one that fails (its certificate, its access code, or no
// answer) is skipped with an info line, never reported as the printer's
// problem. The configured address's error is the one returned. With no
// configured address, a skipped one gives a plain error the supervisor
// retries, and no address at all is driver.ErrNoAddress. A CA file that
// cannot be used is returned at once: it fails at every address. Why each
// address failed is kept in w.tried.
func (w *Watcher) connect(ctx context.Context, p driver.Printer, report func(state, detail string)) (driver.Session, error) {
	serial := w.printer.Serial
	var configured, skipped error
	w.tried = map[string]error{}
	for _, c := range w.addresses() {
		p.Address = c.address
		report(StateConnecting, c.address)
		sess, err := w.drv.Connect(ctx, p)
		if err == nil {
			w.learn(c)
			w.address = c.address
			detail := ""
			if !c.configured {
				detail = "at " + c.address + ", " + c.from
			}
			report(StateConnected, detail)
			return sess, nil
		}
		if ctx.Err() != nil || errors.Is(err, driver.ErrCAFile) {
			return nil, err
		}
		w.tried[addressKey(c.address)] = err
		if c.configured {
			configured = err
			continue
		}
		// Not wrapped: it is not the printer's problem, so it must not
		// read as one a person has to fix.
		logx.Infof("%s: no connection at %s, %s (%v); trying the next address", serial, c.address, c.from, err)
		skipped = fmt.Errorf("printer %s did not work at %s, %s (%v), and the config gives no address. "+
			"Put the printer's address as %s in the entry of printer %s in %s", serial, c.address, c.from, err,
			config.Line("ip", "ADDRESS"), serial, config.Path())
	}
	switch {
	case configured != nil:
		return nil, configured
	case skipped != nil:
		return nil, skipped
	}
	return nil, driver.ErrNoAddress
}

// learn keeps c's address as where the printer is, now that its
// certificate and access code worked there. The configured address (a host
// name too) forgets what was learned: the config is right again.
func (w *Watcher) learn(c candidate) {
	book, serial, address := w.deps.Book, w.printer.Serial, c.address
	if book == nil {
		return
	}
	if c.configured {
		if old := book.Get(serial); old != "" {
			if err := book.Forget(serial); err != nil {
				logx.Warnf("printer %s answers at its configured address %s again, but %s could not be forgotten (%v)",
					serial, address, old, err)
				return
			}
			logx.Infof("%s: the printer answers at its configured address %s again; %s is forgotten", serial, address, old)
		}
		return
	}
	if book.Get(serial) == address {
		return
	}
	if err := book.Set(serial, address, w.deps.Now()); err != nil {
		logx.Warnf("printer %s is now at %s, but that could not be kept (%v); its next announcement finds it again",
			serial, address, err)
		return
	}
	logx.Warnf("printer %s is now at %s", serial, address)
}

// announces waits for the printer to announce itself from an address not
// tried in the last round, reading the table every filePoll, and gives
// that address once it has. It is false when ctx ends first, or when the
// watcher hears no announcements.
func (w *Watcher) announces(ctx context.Context) (string, bool) {
	if w.deps.Heard == nil {
		return "", false
	}
	poll := time.NewTicker(w.filePoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", false
		case <-poll.C:
			if address, ok := w.untried(); ok {
				return address, true
			}
		}
	}
}

// untried is the printer's fresh announced address when the last round
// did not try it.
func (w *Watcher) untried() (string, bool) {
	f, _, ok := w.deps.Heard.Fresh(w.printer.Serial, w.deps.Now())
	if !ok {
		return "", false
	}
	if _, tried := w.tried[addressKey(f.Address)]; tried {
		return "", false
	}
	return f.Address, true
}

// announcedElsewhere is the printer's fresh announced address when it is
// not the configured one, and why it failed in the last round (nil when it
// was not tried).
func (w *Watcher) announcedElsewhere() (address string, why error, ok bool) {
	f, _, ok := w.deps.Heard.Fresh(w.printer.Serial, w.deps.Now())
	if !ok || sameAddress(f.Address, w.printer.IP) {
		return "", nil, false
	}
	return f.Address, w.tried[addressKey(f.Address)], true
}

// wakesOnFiles: a state whose fix may be made in a file the settings name.
func wakesOnFiles(state string) bool {
	return state == StateNoAccessCode || state == StateAccessRefused || state == StateCAFile
}

// wakesOnAnnouncement: a state an announcement from a new address may end,
// as the printer may be there.
func wakesOnAnnouncement(state string) bool {
	return state == StateNoAddress || state == StateCertificateChanged || state == StateWrongPrinter
}

func (w *Watcher) driverPrinter() (driver.Printer, error) {
	code, err := w.printer.AccessCodeValue()
	w.filesSum = w.filesDigest(code, err)
	if err != nil {
		return driver.Printer{}, fmt.Errorf("%w: %w", driver.ErrNoAccessCode, err)
	}
	return driver.Printer{
		Serial: w.printer.Serial, Address: w.printer.IP, AccessCode: code,
		CertSHA256: w.printer.CertSHA256, FTPSCertSHA256: w.printer.FTPSCertSHA256,
		CAFile: w.printer.CAFile, AMSModel: w.printer.AMSModel,
	}, nil
}

// filesChange reads the access code and the CA file every filePoll until
// they are not what got stuck, then is true. It is false when ctx ends
// first.
func (w *Watcher) filesChange(ctx context.Context) bool {
	poll := time.NewTicker(w.filePoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-poll.C:
			code, err := w.printer.AccessCodeValue()
			if w.filesDigest(code, err) != w.filesSum {
				return true
			}
		}
	}
}

// filesDigest is a SHA-256 of an access code as read (or the reason it
// could not be read) and of the CA file's bytes (or the reason they could
// not be read), so that a change shows without keeping the code.
func (w *Watcher) filesDigest(code string, codeErr error) [sha256.Size]byte {
	h := sha256.New()
	if codeErr != nil {
		_, _ = io.WriteString(h, "error\n"+codeErr.Error())
	} else {
		_, _ = io.WriteString(h, "code\n"+code)
	}
	if file := w.printer.CAFile; file != "" {
		h.Write([]byte{0})
		data, err := os.ReadFile(config.SecretPath(file))
		if err != nil {
			_, _ = io.WriteString(h, "error\n"+err.Error())
		} else {
			_, _ = io.WriteString(h, "ca\n")
			h.Write(data)
		}
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// stuck says whether err needs a person, and what to tell them. The fixes
// for trust are `layerdeck ams` options (plan 2b-3); the others are lines to
// put in the config, which init (phase 3) will also write.
func (w *Watcher) stuck(err error) (state, detail string, ok bool) {
	serial := w.printer.Serial
	entry := fmt.Sprintf("in the entry of printer %s in %s", serial, config.Path())
	var trust *driver.TrustError
	switch {
	case errors.Is(err, errArchived):
		return StateArchived, "printer " + serial + " was archived on the website. Restore it there to follow it again", true
	case errors.Is(err, driver.ErrNoAddress):
		return StateNoAddress, "no address for printer " + serial + ". Put " + config.Line("ip", "ADDRESS") + " " + entry, true
	case errors.Is(err, driver.ErrNoAccessCode):
		return StateNoAccessCode, w.noAccessCode(err, entry), true
	case errors.As(err, &trust) && errors.Is(err, driver.ErrNotTrusted):
		return StateNotTrusted, "the certificate of printer " + serial + " is not trusted yet (sha256 " + trust.Presented +
			"). Trust it with " + hint.Command("ams", "--serial", serial, "--trust-new-cert", trust.Presented), true
	case errors.As(err, &trust) && errors.Is(err, driver.ErrCertificateChanged):
		head := "printer " + serial + " presented a different certificate than before (sha256 " +
			trust.Presented + "), so the access code was not sent"
		if elsewhere, ok := w.elsewhere(entry); ok {
			return StateCertificateChanged, head + " at " + w.printer.IP + ". " + elsewhere, true
		}
		return StateCertificateChanged, head + ". If you replaced or reset the printer, run " +
			hint.Command("ams", "--serial", serial, "--repin"), true
	case errors.Is(err, driver.ErrWrongPrinter):
		if elsewhere, ok := w.elsewhere(entry); ok {
			return StateWrongPrinter, err.Error() + ". " + elsewhere, true
		}
		// The CA file is fine: the address or the serial is not.
		return StateWrongPrinter, err.Error() + ". Put the address of printer " + serial + " as " + config.Line("ip", "ADDRESS") +
			" " + entry + ", or, if the printer at that address is the one you mean, its serial as " + config.Line("serial", "SERIAL"), true
	case errors.Is(err, driver.ErrCAFile):
		return StateCAFile, err.Error() + ". Check that the file holds the CA certificate (PEM) that signed the certificate of printer " +
			serial + ", or name another with " + config.Line("ca_file", "FILE") + " " + entry, true
	case errors.Is(err, driver.ErrAccessRefused):
		fix := "put " + config.Line("access_code_file", "FILE") + " " + entry
		if file := w.printer.AccessCodeFile; file != "" {
			fix = "write it to " + config.SecretPath(file)
		}
		return StateAccessRefused, "printer " + serial + " refused the LAN access code. Check the code on the printer's screen and " + fix, true
	}
	return "", "", false
}

// elsewhere says where the printer announced itself, when that is not its
// configured address: something else may answer there now, so the person
// is not told to trust what it presents.
func (w *Watcher) elsewhere(entry string) (string, bool) {
	address, why, ok := w.announcedElsewhere()
	switch {
	case !ok:
		return "", false
	case why == nil:
		return "The printer announced itself at " + address + ", and is being tried there", true
	}
	return "The printer announced itself at " + address + ", but did not connect there either (" + why.Error() +
		"). If that is the printer, put " + config.Line("ip", address) + " " + entry, true
}

// noAccessCode is the detail for a missing access code. An entry that names
// an access_code_file is fixed in that file; one with neither is given the
// line to add. The code is never in it.
func (w *Watcher) noAccessCode(err error, entry string) string {
	head := "no LAN access code for printer " + w.printer.Serial
	file := w.printer.AccessCodeFile
	if file == "" {
		return head + ". Put " + config.Line("access_code_file", "FILE") + " " + entry + " (the code is on the printer's screen)"
	}
	path := config.SecretPath(file)
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		return head + ": cannot read " + path + " (" + pe.Err.Error() + "). Create the file or make it readable, " +
			"and write the code from the printer's screen to " + path
	}
	return head + ": " + path + " is empty. Write the code from the printer's screen to " + path
}

// follow handles one session's events until it ends.
func (w *Watcher) follow(ctx context.Context, sess driver.Session) error {
	progress := make(chan progressItem, 1)
	sender := make(chan struct{})
	// A panic in the sender fails this session, and so this worker, as one
	// in the loop below does; left alone it would end the daemon.
	senderFailed := make(chan error, 1)
	senderCtx, stop := context.WithCancel(ctx)
	go func() {
		defer close(sender)
		defer func() {
			if r := recover(); r != nil {
				telemetry.Capture("printer", r)
				senderFailed <- logx.Recovered("the progress sender of printer "+w.printer.Serial, r)
			}
		}()
		w.sendProgress(senderCtx, progress)
	}()
	defer func() { stop(); <-sender }()

	// A new connection's first report is the driver's baseline; a load
	// still settling from the last one is forgotten, as Python forgets it.
	w.loads.reset()
	if pv, ok := sess.(driver.Previewer); ok && !w.deps.NoPreviews {
		w.previewer = pv
		defer func() { w.previewer = nil }()
	}
	defer w.setLive(nil)
	ticker := time.NewTicker(w.tick)
	defer ticker.Stop()
	events := sess.Events()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-senderFailed:
			return err
		case ev, ok := <-events:
			if !ok {
				return sess.Err()
			}
			if err := w.handle(ctx, ev, progress); err != nil {
				return err
			}
		case <-ticker.C:
			if err := w.timers(ctx, progress); err != nil {
				return err
			}
		}
	}
}

var _ daemon.LiveWorker = (*Watcher)(nil)

// Live is the job on the printer and what its slots hold, as the open
// session's last event left them; nothing while no session is open.
func (w *Watcher) Live() (*control.Job, []control.Slot) {
	w.liveMu.Lock()
	defer w.liveMu.Unlock()
	return w.liveJob, w.liveSlots
}

// setLive keeps ev's job and slots for Live; a nil ev clears them. The
// printer's text is made safe for a terminal here (termsafe.Text), and a
// colour is kept only when it is hex.
func (w *Watcher) setLive(ev *driver.Event) {
	var job *control.Job
	var slots []control.Slot
	if ev != nil {
		if j := ev.Job; j.Phase.Active() {
			job = &control.Job{Name: termsafe.Text(j.Name), Phase: string(j.Phase), Percent: j.Percent, Layer: j.Layer,
				TotalLayers: j.TotalLayers, RemainingMin: j.RemainingMin}
		}
		slots = []control.Slot{}
		for _, t := range ev.Trays.Trays {
			s := control.Slot{Slot: t.Slot, State: string(t.State), Remaining: t.RemainPct}
			if t.Filament != nil {
				s.Material, s.Name = termsafe.Text(t.Material), termsafe.Text(t.Name)
				if colourHex.MatchString(t.ColourHex) {
					s.Colour = strings.ToUpper(t.ColourHex[:6])
				}
			}
			slots = append(slots, s)
		}
	}
	w.liveMu.Lock()
	w.liveJob, w.liveSlots = job, slots
	w.liveMu.Unlock()
}

func (w *Watcher) handle(ctx context.Context, ev driver.Event, progress chan progressItem) error {
	w.trays, w.lastJob, w.firmware, w.inJob = ev.Trays, ev.Job, ev.Firmware, ev.Loads.InJob
	w.setLive(&ev)
	if ev.TraysChanged {
		for _, t := range ev.Trays.Trays {
			if t.State == driver.TrayEmpty {
				w.emptied[t.Slot] = true
			}
		}
		// The watcher's clock, not the driver's stamp: an event buffered
		// while a tick synced is still a change that sync did not carry.
		w.changed, w.changedAt = true, w.deps.Now()
	}
	for _, e := range w.tracker.Observe(ev.Job, ev.At) {
		logx.Infof("%s: print %s %s", w.printer.Serial, e.TaskID, e.State)
		w.pending = append(w.pending, e)
		w.schedulePreview(ctx, e)
		w.record(e)
	}
	w.savePending(ctx)
	w.flushPreviews(ctx)
	w.saveLoads(ctx, w.loads.observe(ev.Loads, w.deps.Now()))
	if ev.Snapshot {
		if err := w.sync(ctx); err != nil {
			return err
		}
	}
	w.offerProgress(progress)
	return nil
}

func (w *Watcher) timers(ctx context.Context, progress chan progressItem) error {
	w.savePending(ctx)
	w.flushPreviews(ctx)
	w.offerProgress(progress)
	now := w.deps.Now()
	w.saveLoads(ctx, w.loads.tick(now, w.inJob))
	if (w.changed && now.Sub(w.changedAt) >= debounce) || now.Sub(w.lastSync) >= heartbeat {
		return w.sync(ctx)
	}
	return nil
}

// settings is Deps.Settings on the event loop, which notes the server for
// lastServer.
func (w *Watcher) settings() (server, token string) {
	server, token = w.deps.Settings()
	if server != "" {
		w.lastServer = server
	}
	return server, token
}

// savePending puts each new print event in the outbox before it is first
// sent, then asks the outbox to send. While the settings give no server,
// it is saved for the last server they gave; with none ever given, it
// waits in memory, quietly, for one. An event the outbox cannot take is
// sent from memory: a passing failure keeps it for later, a refusal drops
// it.
func (w *Watcher) savePending(ctx context.Context) {
	defer func() { w.holding.Store(len(w.pending) > 0) }()
	if len(w.pending) == 0 {
		return
	}
	saved := false
	server, token := w.settings()
	saveTo := server
	if saveTo == "" {
		saveTo = w.lastServer
	}
	for len(w.pending) > 0 && saveTo != "" {
		e := w.pending[0]
		_, err := w.deps.Store.Put("event", w.printer.PrinterID+"/"+e.TaskID+"/"+e.State, http.MethodPost,
			w.eventsPath(), e, saveTo, label(e), w.printer.PrinterID+"/"+e.TaskID)
		if err != nil {
			break
		}
		w.pending = w.pending[1:]
		saved = true
	}
	if saved && w.deps.Wake != nil {
		w.deps.Wake()
	}
	now := w.deps.Now()
	for len(w.pending) > 0 && !now.Before(w.sendHold) && token != "" {
		e := w.pending[0]
		_, answer, err := w.deps.Client.Do(ctx, http.MethodPost, server, w.eventsPath(), e, token)
		var he *api.HTTPError
		switch {
		case err == nil:
			if note, _ := answer["note"].(string); note != "" {
				logx.Infof("%s: print %s: %s", w.printer.Serial, e.State, note)
			}
		case errors.As(err, &he) && he.Status == http.StatusTooManyRequests:
			w.sendHold = now.Add(retryAfter(he))
			return
		case errors.As(err, &he) && (he.Status >= 500 || he.Status == http.StatusUnauthorized):
			w.sendHold = now.Add(retryDelay)
			logx.Warnf("%s: print event %s not delivered (%d); retrying", w.printer.Serial, e.State, he.Status)
			return
		case errors.As(err, &he):
			logx.Warnf("%s: the server refused print event %s (%d)", w.printer.Serial, e.State, he.Status)
		default:
			w.sendHold = now.Add(retryDelay)
			logx.Warnf("%s: print event %s not delivered (%v); retrying", w.printer.Serial, e.State, err)
			return
		}
		w.pending = w.pending[1:]
	}
}

// saveLoads puts each settled filament load in the outbox, then asks the
// outbox to send, as Python's flush_loads does. A load the outbox cannot
// take is sent once from memory and dropped when that fails: it is an
// estimate, and the next weighing finds the filament anyway.
func (w *Watcher) saveLoads(ctx context.Context, bodies []LoadBody) {
	if len(bodies) == 0 {
		return
	}
	server, token := w.settings()
	saveTo := server
	if saveTo == "" {
		saveTo = w.lastServer
	}
	saved := false
	for _, b := range bodies {
		what := "filament load into slot " + strconv.Itoa(b.Slot)
		logx.Infof("%s: %s", w.printer.Serial, what)
		if saveTo != "" {
			_, err := w.deps.Store.Put("load", w.printer.PrinterID+"/"+b.LoadKey, http.MethodPost, w.loadsPath(), b, saveTo,
				what, w.printer.PrinterID+"/loads")
			if err == nil {
				saved = true
				continue
			}
		}
		if server == "" || token == "" {
			logx.Warnf("%s: %s not delivered (no server or token to send it with); dropped", w.printer.Serial, what)
			continue
		}
		if _, _, err := w.deps.Client.Do(ctx, http.MethodPost, server, w.loadsPath(), b, token); err != nil {
			logx.Warnf("%s: %s not delivered (%v); dropped", w.printer.Serial, what, err)
		}
	}
	if saved && w.deps.Wake != nil {
		w.deps.Wake()
	}
}

func (w *Watcher) loadsPath() string {
	return "/v1/printers/" + w.printer.PrinterID + "/filament-loads"
}

func (w *Watcher) eventsPath() string { return "/v1/printers/" + w.printer.PrinterID + "/print-events" }

// colourHex is a slot's colour as the printer reports it: RRGGBB, with or
// without an alpha byte.
var colourHex = regexp.MustCompile(`^[0-9A-Fa-f]{6}([0-9A-Fa-f]{2})?$`)

// record adds a job's end to the local history: its title, this
// printer's name (else its serial) and its result, made safe for a
// terminal, and the server it was recorded for.
func (w *Watcher) record(e JobEvent) {
	if w.deps.Record == nil || e.State == "started" {
		return
	}
	title := e.SubtaskName
	if title == "" {
		title = e.TaskID
	}
	name := w.printer.Name
	if name == "" {
		name = w.printer.Serial
	}
	w.settings() // the server the event goes to: lastServer
	w.deps.Record(history.Entry{At: e.EndedAt, From: history.FromPrinter, Title: termsafe.Text(title),
		Printer: termsafe.Text(name), Result: termsafe.Text(e.State), Server: w.lastServer})
}

func label(e JobEvent) string {
	name := e.SubtaskName
	if name == "" {
		name = e.TaskID
	}
	return name + " " + e.State
}

// sync sends what every slot holds (POST /v1/printers/{id}/ams). The
// report is never kept in the outbox: the next one says all of it again.
func (w *Watcher) sync(ctx context.Context) error {
	now := w.deps.Now()
	server, token := w.settings()
	if now.Before(w.syncHold) || token == "" || !w.trays.Complete {
		return nil
	}
	body := TrayBody(w.trays, w.emptied, w.deps.Instance, w.deps.Host, now, w.device(now))
	_, answer, err := w.deps.Client.Do(ctx, http.MethodPost, server, "/v1/printers/"+w.printer.PrinterID+"/ams", body, token)
	var he *api.HTTPError
	switch {
	case err == nil:
		w.lastSync, w.changed = now, false
		clear(w.emptied)
		w.noteSlots(answer)
	case errors.As(err, &he) && he.Status == http.StatusGone:
		return errArchived
	case errors.As(err, &he) && he.Status == http.StatusTooManyRequests:
		w.syncHold = now.Add(retryAfter(he))
	case errors.As(err, &he) && he.Status == http.StatusUnauthorized:
		w.syncHold = now.Add(rejectedDelay)
	case errors.As(err, &he) && he.Status < 500:
		// Refused: trying again at once would be refused again.
		logx.Warnf("%s: the server refused the tray report (%d)", w.printer.Serial, he.Status)
		w.lastSync, w.changed = now, false
	case ctx.Err() != nil: // the watcher stops: nothing to tell
	default:
		logx.Warnf("%s: tray report not delivered (%v); retrying in %s", w.printer.Serial, err, retryDelay)
		w.syncHold = now.Add(retryDelay)
	}
	return nil
}

// firmwareShape is a firmware version as the server takes it
// ("01.03.00.00"; Python's FIRMWARE_SHAPE).
var firmwareShape = regexp.MustCompile(`^[0-9.]{1,32}$`)

func validFirmware(v string) bool { return firmwareShape.MatchString(v) }

// device is the tray report's device member, as Python's Bridge.device:
// the firmware from the session, else from the announcement, and the
// announced LAN-only mode and binding with when they were heard. Anything
// on the network can announce any serial, so an announcement counts only
// within the last hour and from the address the watcher is connected to,
// where the pinned certificate and the access code worked, compared as IP
// addresses. A session opened at a configured host name gets no announced
// facts: those need an IP address as "ip", or an announced or learned
// address. A fact not known is left out, and the server keeps what it has
// for it.
func (w *Watcher) device(now time.Time) map[string]any {
	device := map[string]any{}
	if validFirmware(w.firmware) {
		device["firmware"] = w.firmware
	}
	f, at, ok := w.deps.Heard.Fresh(w.printer.Serial, now)
	if !ok || !sameAddress(f.Address, w.address) {
		return device
	}
	device["announced_at"] = utc(at)
	if f.Connection != "" {
		device["connection"] = f.Connection
	}
	if f.Bound != "" {
		device["bound"] = f.Bound == "yes"
	}
	if _, known := device["firmware"]; !known && validFirmware(f.Firmware) {
		device["firmware"] = f.Firmware
	}
	return device
}

// noteSlots logs what the server did with each slot.
func (w *Watcher) noteSlots(answer map[string]any) {
	slots, _ := answer["slots"].([]any)
	for _, s := range slots {
		slot, _ := s.(map[string]any)
		index, _ := slot["slot_index"].(float64)
		switch slot["status"] {
		case "auto_assigned":
			logx.Infof("%s: slot %d matched automatically; undo on the printer page if it is wrong", w.printer.Serial, int(index)+1)
		case "needs_confirmation":
			logx.Infof("%s: slot %d: pick its spool on the printer page", w.printer.Serial, int(index)+1)
		}
	}
}

type progressItem struct {
	key  string
	body *Progress
}

// offerProgress hands a due report to the sender; it replaces one not yet
// sent.
func (w *Watcher) offerProgress(progress chan progressItem) {
	job := w.lastJob
	ready := job.Key != "" && job.Key == w.tracker.Active()
	for _, e := range w.pending {
		if e.TaskID == job.Key {
			ready = false
		}
	}
	body := w.dueProgress(job, ready)
	if body == nil {
		return
	}
	select {
	case <-progress:
	default:
	}
	progress <- progressItem{key: job.Key, body: body}
}

// dueProgress asks the pacer for a report. The lock is released even if
// this panics (the clock, say), so the sender is never left waiting on it
// while the watcher still shows connected.
func (w *Watcher) dueProgress(job driver.Job, ready bool) *Progress {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pacer.due(job, ready, w.deps.Now())
}

// sendProgress sends reports one at a time, apart from the event loop, so
// a slow server never holds up the printer's reports. A report that fails
// is dropped: the next one says more.
func (w *Watcher) sendProgress(ctx context.Context, progress chan progressItem) {
	for {
		select {
		case <-ctx.Done():
			return
		case item := <-progress:
			server, token := w.deps.Settings()
			if token == "" {
				continue
			}
			path := "/v1/printers/" + w.printer.PrinterID + "/jobs/" + api.QuoteSegment(item.key) + "/progress"
			_, _, err := w.deps.Client.Do(ctx, http.MethodPut, server, path, item.body, token)
			w.progressSent(item.key, err)
		}
	}
}

// progressSent tells the pacer how a report went. The lock is released
// even if this panics, so the event loop is never left waiting on it.
func (w *Watcher) progressSent(key string, err error) {
	var he *api.HTTPError
	w.mu.Lock()
	defer w.mu.Unlock()
	switch {
	case err == nil:
	case errors.As(err, &he) && he.Status == http.StatusTooManyRequests:
		w.pacer.hold(w.deps.Now().Add(retryAfter(he)))
	case errors.As(err, &he) && he.Status == http.StatusConflict:
		w.pacer.end(key)
	default:
		logx.Infof("%s: progress of job %s not sent (%v); dropped", w.printer.Serial, key, err)
	}
}

// retryAfter is a 429's Retry-After in seconds, or a minute.
func retryAfter(he *api.HTTPError) time.Duration {
	if he.Header != nil {
		if n, err := strconv.Atoi(he.Header.Get("Retry-After")); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
	}
	return defaultRetryAfter
}
