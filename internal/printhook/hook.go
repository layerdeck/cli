package printhook

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/link"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/pyfmt"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/telemetry"
	"github.com/layerdeck/cli/internal/termsafe"
	"github.com/layerdeck/cli/internal/version"
)

// ScriptName is how this client names itself on the event stream and in
// version checks.
const ScriptName = "layerdeck"

const usage = `usage: layerdeck [print] PATH.gcode [--dry-run | --flush | --preview OUT.png] [--server URL]
       layerdeck link [--server URL]
       layerdeck listen
`

// reasonMax bounds a reason in the log: a server's error text can be long.
const reasonMax = 300

// Test seams.
var (
	openBrowser = link.OpenBrowser
	build       = Build
	hookBudget  = outbox.HookBudget
	putItem     = (*outbox.Store).Put
	now         = time.Now // sliced_at
)

// saveReserve is the end of the hook's budget the one-time Python import
// leaves for saving and sending this print.
const saveReserve = 3 * time.Second

// LogPath is $LAYERDECK_LOG, else layerdeck_print.log next to the binary:
// the name the Python script used, so one log follows a person who
// switches.
func LogPath() string {
	if p := os.Getenv("LAYERDECK_LOG"); p != "" {
		return p
	}
	exe, err := os.Executable()
	if err != nil {
		return "layerdeck_print.log"
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	return filepath.Join(filepath.Dir(exe), "layerdeck_print.log")
}

func linkWait() time.Duration {
	if n, err := strconv.Atoi(os.Getenv("LAYERDECK_LINK_WAIT")); err == nil {
		return time.Duration(n) * time.Second
	}
	return 90 * time.Second
}

// OpenStore is the outbox in the state folder, with every change checking
// the state root down to the outbox (Root). Until one copy is complete it
// copies in the Python outbox's items, for every server (delivery sends
// each to its own); an incomplete copy is tried again next time.
func OpenStore(client *api.Client) *outbox.Store { return openStore(client, time.Time{}) }

// ReadStore is the outbox in the state folder as OpenStore makes it, but
// without the Python import: for status and doctor, which only read it and
// change nothing. Python's items are not counted until the hook or the
// daemon has copied them in.
func ReadStore(client *api.Client) *outbox.Store {
	store := outbox.New(state.OutboxDir(), client)
	store.Root = state.Dir()
	return store
}

// openStore is OpenStore with a deadline (the hook's). The one-time import
// of Python's outbox, its lock waits and its copying, ends saveReserve
// before the deadline, and goes on next run (outbox.ImportPythonBy); the
// wait for the write lock in Put ends by the deadline.
func openStore(client *api.Client, deadline time.Time) *outbox.Store {
	store := ReadStore(client)
	var importBy time.Time
	if !deadline.IsZero() {
		importBy = deadline.Add(-saveReserve)
		store.PutWait = capWait(store.PutWait, deadline)
	}
	if _, err := store.ImportPythonBy(outbox.PythonDir(config.PythonPath()), importBy); err != nil {
		logx.Infof("the Python outbox was not copied this time (%s); trying again next run", bounded(err.Error()))
	}
	return store
}

// capWait is wait cut to what is left before deadline. At 0 a lock is
// still tried once.
func capWait(wait time.Duration, deadline time.Time) time.Duration {
	return max(0, min(wait, time.Until(deadline)))
}

// commandName is the command Main runs for args, as a crash report names
// it: link, listen, or print (the slicer hook and print).
func commandName(args []string) string {
	if len(args) > 0 {
		switch args[0] {
		case "--link":
			return "link"
		case "--listen":
			return "listen"
		}
	}
	return "print"
}

// Main runs the print command. With a G-code path it always returns 0.
func Main(args []string, stdout, stderr io.Writer) (code int) {
	// First, so that no panic below escapes: the slicer must see exit 0.
	// Until PathGiven has answered, any argument may be the G-code's.
	pathGiven := len(args) > 0
	defer func() {
		if r := recover(); r != nil {
			telemetry.Capture(commandName(args), r)
			logx.Errorf("unexpected failure; the G-code is untouched: %v", bounded(fmt.Sprint(r)))
			code = 1
			if pathGiven {
				code = 0
			}
		}
		logx.Close() // after the panic is logged, so the log file has it
	}()
	// The hook's one budget starts now: every wait below ends by it.
	deadline := time.Now().Add(hookBudget)
	pathGiven = PathGiven(args)
	opts, err := ParseArgs(args)
	if errors.Is(err, errHelp) {
		fmt.Fprint(stdout, usage)
		return 0
	}
	logx.Setup(LogPath())
	e := out.New(stderr, os.Getenv, false)
	if err != nil {
		e.Error("layerdeck: ", err.Error(), out.Fix{})
		fmt.Fprint(stderr, usage)
		if pathGiven { // the slicer's call: never fail the slice
			logx.Warnf("layerdeck: %v; this slice is not recorded; fix the post-processing line", err)
			return 0
		}
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		if !needsConfig(opts) {
			logx.Warnf("%v", err)
		} else {
			// The fallback is the default server with no credentials: never
			// link, switch, save or send on it.
			logx.Warnf("%v; nothing was saved or sent", err)
			e.Error("layerdeck: ", err.Error()+". Nothing was saved or sent", out.Fix{})
			if opts.GCode != "" {
				return 0
			}
			return 1
		}
	}
	if opts.Server != "" {
		// A slicer's call has the budget's deadline; link and listen wait as long as they need.
		var switchBy time.Time
		if opts.GCode != "" {
			switchBy = deadline
		}
		next, err := setServer(cfg, opts.Server, opts.DryRun, switchBy)
		if err != nil {
			// Never go on against the old server: link and listen fail, and
			// the slicer's call sends nothing, but must not fail the slice.
			logx.Warnf("%v", err)
			e.Error("layerdeck: ", err.Error(), out.Fix{})
			if opts.GCode != "" {
				return 0
			}
			return 1
		}
		cfg = next
	}
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	linker := link.New(client, stderr)
	linker.Open = openBrowser

	switch {
	case opts.Link:
		return runLink(context.Background(), linker, &cfg, e)
	case opts.Listen:
		return runListen(client, OpenStore(client), stderr, e)
	case opts.GCode == "":
		fmt.Fprint(stderr, usage)
		return 0 // a misconfigured hook must still not fail the slice
	case opts.Preview != "":
		return writePreview(opts.GCode, opts.Preview, e)
	case opts.Flush:
		_, est, err := build(opts.GCode)
		if err != nil {
			e.Fail(fmt.Sprintf("cannot read %s: %v", opts.GCode, err))
			return 1
		}
		fmt.Fprintln(stdout, gcode.FormatFlush(est))
		return 0
	}
	// From here on nothing may fail the slice, and nothing outlives the
	// budget: the link claim and every send take this context.
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	submitSafely(ctx, client, linker, &cfg, opts.GCode, opts.DryRun, deadline, stdout, stderr)
	return 0
}

// needsConfig reports whether the run acts on the config: link, listen, a
// --server that is saved (anything but --dry-run), and a slicer's call that
// saves and sends. --dry-run, --flush and --preview read only the G-code.
func needsConfig(opts Options) bool {
	switch {
	case opts.Link, opts.Listen:
		return true
	case opts.Server != "" && !opts.DryRun:
		return true // setServer saves the config, whatever else the run does
	case opts.DryRun || opts.Flush || opts.Preview != "":
		return false
	}
	return opts.GCode != ""
}

// shown is a server address for a message: its canonical form, never a
// user name, password, query or fragment.
func shown(server string) string { return api.Shown(server) }

// switchWait bounds the wait for the outbox's write lock at a server
// switch: a writer holds it for milliseconds.
const switchWait = 2 * time.Second

// setServer is --server. It returns the config this run uses, or an error
// when the server cannot be used; then nothing changed, neither the config
// nor the queue, and the caller stops rather than act against the old
// server. The address is parsed first and kept in its canonical form. The
// same server changes nothing. A different one drops the old server's
// token and pending link, and stops using token_file, because they belong
// to that server. Then, holding the outbox's write lock, the config is
// saved, and only then the old server's records are cleared (state.Clear),
// as the spec says. Under --dry-run the returned config is a copy for this
// run only: nothing is saved or cleared, and ParseArgs refuses --dry-run
// with --link and --listen, which save. A deadline that is set (the
// slicer's call) cuts the wait for the write lock to the time left; zero is
// no deadline.
func setServer(cfg config.Config, server string, dryRun bool, deadline time.Time) (config.Config, error) {
	to, err := api.ParseServer(server)
	if err != nil {
		return cfg, fmt.Errorf("--server %s is not used: %s", shown(server), reason(err))
	}
	old := cfg.ServerOrDefault()
	if api.SameServer(old, to.String()) {
		return cfg, nil
	}
	next := cfg
	next.Server = to.String()
	next.Token, next.PendingLink, next.TokenFile = "", nil, ""
	if dryRun {
		logx.Infof("--dry-run: using %s for this run only; the config is not saved", to)
		return next, nil
	}
	put := config.Line("server", to.String())
	if why := config.ReadOnly(); why != "" {
		return cfg, fmt.Errorf("--server %s is not used: %w. To use this server, put this line in it: %s",
			to, &config.ReadOnlyError{Path: config.Path(), Reason: why}, put)
	}
	// No queue writer runs from here until the old server's records are
	// gone: one that saved before is cleared with them, one that comes
	// after waits.
	wait := switchWait
	if !deadline.IsZero() {
		wait = capWait(wait, deadline)
	}
	lock, err := state.LockQueue(wait)
	if err != nil {
		return cfg, fmt.Errorf("--server %s is not used: the outbox %s is busy or unsafe (%s). Try again in a moment",
			to, state.OutboxDir(), reason(err))
	}
	defer func() { _ = lock.Unlock() }()
	// SavePending saves the config, then drops this config's pending link
	// file. A crash between the two leaves it naming the old server, and
	// Load ignores it for the new one.
	if err := config.SavePending(&next); err != nil {
		if saved, lerr := config.Load(); lerr != nil || !api.SameServer(saved.ServerOrDefault(), to.String()) {
			return cfg, fmt.Errorf("--server %s is not used: %w. To use this server, put this line in the config: %s",
				to, err, put)
		}
		logx.Warnf("the server is now %s, but the pending link %s could not be removed (%s); it is not used for %s",
			to, config.PendingPath(), reason(err), to)
	}
	if cfg.TokenFile != "" {
		logx.Warnf("token_file %s holds the token for %s, so it is no longer used; link this computer to %s with: %s",
			cfg.TokenFile, shown(old), to, hint.Command("link"))
	}
	// The local history was the old account's.
	if err := history.Clear(); err != nil {
		logx.Warnf("the server changed from %s to %s, but the local history %s could not be cleared (%s); delete it by hand",
			shown(old), to, history.Path(), reason(err))
	}
	dropped, err := state.Clear(lock, state.ClearOptions{
		Owns:   func(s string) bool { return api.SameServer(s, old) },
		Config: config.Path(),
		Keep:   []string{outbox.PythonDir(config.PythonPath())},
	})
	if err != nil {
		logx.Warnf("the server changed from %s to %s, but the old server's saved items in %s could not be cleared: %s; drop them with: %s",
			shown(old), to, state.OutboxDir(), reason(err), hint.Command("outbox", "clear", "--other-servers"))
		return next, nil
	}
	logx.Infof("the server changed from %s to %s: cleared the old server's records (%d saved items for %s dropped)",
		shown(old), to, dropped, shown(old))
	return next, nil
}

func runLink(ctx context.Context, linker *link.Linker, cfg *config.Config, e *out.Out) int {
	token, err := linker.Interactive(ctx, cfg, linkWait())
	if err != nil {
		reason := requestReason(err, cfg.ServerOrDefault())
		e.Line(style.Bad, "Link failed: "+reason, "link failed: "+reason)
		return 1
	}
	if token == "" {
		e.Error("", "not approved yet", out.Try("Approve it in the browser, then run", hint.Command("link")))
		return 1
	}
	e.Success("linked")
	tellDaemon()
	return 0
}

// tellDaemon asks a running daemon to read the config now, so it uses the
// new token at once rather than at its next look. With no daemon it does
// nothing.
func tellDaemon() {
	if err := control.Reload(context.Background(), netx.Dial(), control.Path(), control.PokeTimeout); err == nil {
		logx.Infof("told the running daemon to use the new link")
	}
}

func runListen(client *api.Client, store *outbox.Store, stderr io.Writer, e *out.Out) int {
	// A running daemon already holds the stream and sends saved items; a
	// second stream would show this computer twice on the website.
	if hello, err := control.Call(context.Background(), netx.Dial(), control.Path(), control.PokeTimeout, control.Message{}); err == nil {
		e.Info(fmt.Sprintf("the Layerdeck daemon (run %s) already answers the website's Test button and sends saved items, so listen stops here. See it with: %s",
			hello.RunID, hint.Command("status")))
		return 0
	}
	e.Info(fmt.Sprintf("%s %s listening for website tests. Ctrl-C to stop", ScriptName, version.Version))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	listen.New(client, store, ScriptName, version.Version, stderr).Run(ctx)
	return 0
}

// sameFile reports whether a and b are one file: the same path, a symlink
// to it, or a hard link of it.
func sameFile(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// replaceFile writes data to a temporary file beside out and renames it
// over out: nothing is written through a link at out, and a reader never
// sees half a picture.
func replaceFile(dest string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(dest), ".layerdeck-preview-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o644) // a picture for the person, as Python writes it
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// writePreview is --preview: the preview the print would carry, written to
// dest. The G-code is never written: dest may not be the G-code itself.
func writePreview(path, dest string, e *out.Out) int {
	if sameFile(path, dest) {
		e.Fail(fmt.Sprintf("%s is the G-code itself (the same file, a link to it, or a hard link of it). Choose another file for the preview", dest))
		return 1
	}
	p := gcode.ThumbnailPreview(path)
	if p == nil {
		info, err := gcode.Parse(path)
		if err != nil {
			e.Fail(fmt.Sprintf("cannot read %s: %v", path, err))
			return 1
		}
		p = gcode.RenderedPreview(path, info, "iso")
	}
	if p == nil {
		e.Fail(fmt.Sprintf("%s has no thumbnail and no toolpath to draw", path))
		return 1
	}
	data, err := base64.StdEncoding.DecodeString(p.DataB64)
	if err != nil {
		e.Fail(fmt.Sprintf("the preview of %s is not valid base64: %v", path, err))
		return 1
	}
	if err := replaceFile(dest, data); err != nil {
		e.Fail(fmt.Sprintf("cannot write the preview to %s: %v", dest, err))
		return 1
	}
	e.Success(fmt.Sprintf("wrote the %s preview (%s) to %s", p.Kind, p.ContentType, dest))
	return 0
}

func submitSafely(ctx context.Context, client *api.Client, linker *link.Linker, cfg *config.Config,
	path string, dryRun bool, deadline time.Time, stdout, stderr io.Writer) {
	defer func() {
		if r := recover(); r != nil {
			telemetry.Capture("print", r)
			logx.Errorf("unexpected failure; the G-code is untouched: %v", bounded(fmt.Sprint(r)))
		}
	}()
	if err := submit(ctx, client, linker, cfg, path, dryRun, deadline, stdout, stderr); err != nil {
		logx.Warnf("%s", reason(err))
	}
}

var (
	// credentialRE is the user name and password of an address in a message.
	credentialRE = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@]*@`)
	bearerRE     = regexp.MustCompile(`(?i)bearer\s+\S+`)
)

// bounded is text for the log: no credentials of an address, no bearer
// token, and at most reasonMax characters.
func bounded(s string) string {
	s = credentialRE.ReplaceAllString(s, "${1}REDACTED@")
	s = bearerRE.ReplaceAllString(s, "Bearer REDACTED")
	if r := []rune(s); len(r) > reasonMax {
		s = string(r[:reasonMax]) + "…"
	}
	return s
}

// reason says why something failed, bounded and without credentials. The
// errors of the packages this one calls carry their own fix (an address
// that cannot be used, a read-only config, a busy folder); a request that
// failed is told by requestReason, which names the server.
func reason(err error) string {
	var he *api.HTTPError
	var ue *url.Error
	switch {
	case errors.As(err, &he):
		return fmt.Sprintf("the server answered HTTP %d", he.Status)
	case errors.Is(err, context.DeadlineExceeded):
		return "the time ran out before the server answered"
	case errors.Is(err, context.Canceled):
		return "stopped before the server answered"
	case errors.As(err, &ue):
		return bounded("could not reach the server: " + ue.Err.Error()) // without the URL
	}
	return bounded(err.Error())
}

// requestReason says what failed when a request to server (a link's start
// or claim) did not give an answer: the server, the cause and what to do.
// The link and the client return the cause as it came (an *api.HTTPError
// is only "HTTP 404", a context error only its own text), so it is told
// here.
func requestReason(err error, server string) string {
	var he *api.HTTPError
	var ue *url.Error
	at := shown(server)
	switch {
	case errors.As(err, &he):
		switch {
		case he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden:
			return hint.RejectedToken()
		case he.Status == http.StatusTooManyRequests:
			return fmt.Sprintf("%s asked to wait (HTTP 429). Try again in a minute", at)
		case he.Status == http.StatusNotFound || he.Status == http.StatusGone:
			return fmt.Sprintf("%s answered HTTP %d, so it is not a Layerdeck server that knows this link. Check the address, or set it with: %s",
				at, he.Status, hint.Command("link", "--server", "URL"))
		case he.Status >= 500:
			return fmt.Sprintf("%s has an error (HTTP %d). Try again in a few minutes", at, he.Status)
		}
		return fmt.Sprintf("%s refused the request (HTTP %d). Check that the address is a Layerdeck server", at, he.Status)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("%s did not answer in time. Try again in a moment", at)
	case errors.Is(err, context.Canceled):
		return fmt.Sprintf("the request to %s was stopped before it was answered. Run it again", at)
	case errors.As(err, &ue):
		return bounded(fmt.Sprintf("could not reach %s (%s). Check the address and your network connection", at, ue.Err))
	}
	return reason(err)
}

// remember adds the print to the local history, with its outbox item
// (saved), which tells the status screen whether it still waits, and the
// server it was saved for. A history that cannot be written is logged:
// the print itself is saved.
func remember(body Body, what, saved, server string) {
	var grams float64
	for _, c := range body.Consumptions {
		grams += c.EstimatedG
	}
	total := pyfmt.Round(grams, 2)
	// The names come from the G-code, so they are made safe for a terminal.
	err := history.AppendIf(history.Entry{At: body.SlicedAt, From: history.FromSlicer, Title: termsafe.Text(what),
		Printer: termsafe.Text(body.PrinterModel), Grams: &total, Outbox: filepath.Base(saved), Server: server},
		HistoryCurrent(server, false))
	switch {
	case errors.Is(err, history.ErrOtherAccount):
		logx.Infof("print %s is saved for %s, which this computer no longer uses, so the local history does not list it", what, server)
	case err != nil:
		logx.Warnf("print %s is saved, but the local history %s could not be written (%s); the status screen will not list it",
			what, history.Path(), reason(err))
	}
}

// HistoryCurrent is, for history.AppendIf, whether an entry recorded for
// server still belongs to this computer's account, as the config says
// now: the same server and, with linked, a token or a pending link. A
// server change and an unlink change the config before they clear the
// history, and an unlink removes the token and the pending link. A print
// from the slicer is kept without a link: it is sent once there is one.
func HistoryCurrent(server string, linked bool) func() bool {
	return func() bool {
		cfg, err := config.LoadReadOnly()
		if err != nil || server == "" || !api.SameServer(cfg.ServerOrDefault(), server) {
			return false
		}
		if !linked || cfg.PendingLink != nil {
			return true
		}
		token, err := cfg.TokenValue()
		return err == nil && token != ""
	}
}

func label(body Body) string {
	parts := []string{}
	for _, s := range []string{body.ProjectName, body.PlateName} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		return body.GCodeHash[:12]
	}
	return strings.Join(parts, " ")
}

func logAnswer(status int, resp map[string]any, what string) {
	switch status {
	case http.StatusCreated:
		logx.Infof("recorded print %v (%s)", resp["id"], what)
	case http.StatusOK:
		logx.Infof("print already recorded as %v", resp["id"])
	default:
		logx.Warnf("unexpected status %d: %s", status, bounded(fmt.Sprint(resp)))
	}
}

func submit(ctx context.Context, client *api.Client, linker *link.Linker, cfg *config.Config,
	path string, dryRun bool, deadline time.Time, stdout, stderr io.Writer) error {
	body, est, err := build(path)
	if err != nil {
		return fmt.Errorf("cannot read the G-code %s (%s), so no print is recorded. Slice again, or check that the file exists and this user can read it",
			path, bounded(err.Error()))
	}
	// The estimate is advice for the next slice; the print carries its
	// grams for information only.
	text := gcode.FormatFlush(est)
	for _, line := range strings.Split(text, "\n") {
		logx.Infof("%s", line)
	}
	if dryRun {
		// json.dumps(body, indent=2), byte for byte (Task 12).
		fmt.Fprintf(stdout, "%s\n", EncodeIndent(body))
		fmt.Fprintln(stderr, text)
		return nil
	}
	sent := FitBody(body)
	// When it was sliced: a print sent late from the outbox is dated to it,
	// so the printer's job events still find it.
	sent.SlicedAt = now().UTC().Format("2006-01-02T15:04:05Z")
	what := label(sent)
	server := cfg.ServerOrDefault()
	store := openStore(client, deadline)
	store.PutWait = capWait(store.PutWait, deadline) // the import may have used some of it

	// 1. Saved, written and fsynced, before anything is sent: a slice made
	// offline, before the link is approved, or with a revoked token is sent
	// later. The bytes are Python's (Encode), stored and sent as they are.
	saved, err := putItem(store, "print", sent.GCodeHash+"\n"+sent.PlateName, http.MethodPost, "/v1/prints",
		json.RawMessage(Encode(sent)), server, what, "")
	if err != nil {
		logx.Warnf("could not save print %s in the outbox %s (%s), so it is not sent: only a saved print leaves this computer; make that folder writable by this user, then slice again",
			what, store.Dir, bounded(err.Error()))
		return nil
	}
	remember(sent, what, saved, server)
	// 2. A running daemon sends it. No daemon is the usual case before
	// `layerdeck run` and says nothing; a daemon that did not take the
	// poke (too slow, another version, a pipe held by another user) is
	// named, and this process sends it all the same.
	switch err := control.Poke(ctx, netx.Dial(), control.Path(), control.PokeTimeout); {
	case err == nil:
		logx.Infof("saved print %s; the background service sends it", what)
		return nil
	case !errors.Is(err, control.ErrNoDaemon):
		logx.Infof("the Layerdeck daemon did not take the poke for print %s (%s), so this slice sends it itself; check the daemon with: %s",
			what, bounded(err.Error()), hint.Command("doctor"))
	}
	// 3. Else this process: the token (one claim of a pending link, or a
	// new link), then the outbox, within what is left of the budget.
	token, err := linker.EnsureToken(ctx, cfg)
	if err != nil {
		logx.Infof("saved print %s to send later (%s)", what, requestReason(err, server))
		return nil
	}
	if token == "" { // link pending: sent after approval, by the next slice or a background process
		logx.Infof("saved print %s to send later (this computer is not linked yet)", what)
		return nil
	}
	r := store.Flush(ctx, outbox.FlushOptions{
		Server: server, Token: token, Wait: time.Until(deadline), Deadline: deadline, Must: filepath.Base(saved),
	})
	switch r.Outcome(saved) {
	case "sent":
		status, resp := r.Response(saved)
		logAnswer(status, resp, what)
	case "waiting":
		why := r.Stopped
		if why == "" {
			why = "not sent yet"
		}
		logx.Warnf("saved print %s to send later (%s)", what, bounded(why))
		if strings.HasPrefix(r.Stopped, "the token was refused") {
			logx.Warnf("%s", hint.RejectedToken())
		}
	}
	return nil
}
