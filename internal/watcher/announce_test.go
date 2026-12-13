package watcher

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
)

const (
	configured = "192.168.1.110"
	announced  = "192.168.1.77"
)

func TestAnAnnouncementIsFreshForAnHour(t *testing.T) {
	a := NewAnnouncements()
	at := time.Unix(1764500000, 0)
	a.Heard(driver.Found{Serial: "01p00a000000001", Address: announced}, at)
	if f, heard, ok := a.Fresh("01P00A000000001", at.Add(59*time.Minute)); !ok || f.Address != announced || !heard.Equal(at) {
		t.Fatalf("Fresh = %+v, %v, %v", f, heard, ok)
	}
	if _, _, ok := a.Fresh("01P00A000000001", at.Add(time.Hour)); ok {
		t.Fatal("an announcement an hour old is still fresh")
	}
	if _, _, ok := a.Fresh("01P00A000000002", at); ok {
		t.Fatal("another serial's announcement")
	}
	var none *Announcements
	none.Heard(driver.Found{Serial: "X"}, at)
	if _, _, ok := none.Fresh("X", at); ok {
		t.Fatal("a nil table heard something")
	}
}

// Any host on the network can announce any serial, so the table keeps
// only what is fresh, and at most announceMax serials: the oldest go first.
func TestTheAnnouncementTableIsBounded(t *testing.T) {
	a := NewAnnouncements()
	at := time.Unix(1764500000, 0)
	serial := func(i int) string { return fmt.Sprintf("SN%05d", i) }
	for i := range announceMax + 44 {
		a.Heard(driver.Found{Serial: serial(i), Address: announced}, at.Add(time.Duration(i)*time.Second))
	}
	now := at.Add(time.Duration(announceMax+44) * time.Second)
	if n := len(a.seen); n != announceMax {
		t.Fatalf("%d serials kept, want %d", n, announceMax)
	}
	if _, _, ok := a.Fresh(serial(43), now); ok {
		t.Fatal("the oldest serials were kept")
	}
	if _, _, ok := a.Fresh(serial(44), now); !ok {
		t.Fatal("a serial within the cap was dropped")
	}
	// A serial heard again is not new: it stays, and pushes nothing out.
	a.Heard(driver.Found{Serial: serial(44), Address: announced}, now)
	if _, _, ok := a.Fresh(serial(45), now); !ok || len(a.seen) != announceMax {
		t.Fatalf("hearing a known serial again dropped another; %d kept", len(a.seen))
	}
	// An hour later, everything older is gone.
	later := now.Add(fresh)
	a.Heard(driver.Found{Serial: "LATE", Address: announced}, later)
	if n := len(a.seen); n != 1 {
		t.Fatalf("%d serials kept after an hour, want 1", n)
	}
}

// addressRig is a rig whose watcher hears announcements and keeps learned
// addresses, with its log.
func addressRig(t *testing.T, ip string) (*rig, *lockedLog) {
	t.Helper()
	p := printerConfig()
	p.IP = ip
	r := newRig(t, p)
	r.w.deps.Heard = NewAnnouncements()
	r.w.deps.Book = addrbook.Open(filepath.Join(t.TempDir(), "addresses.json"))
	log := &lockedLog{}
	t.Cleanup(logx.SetOutput(log))
	return r, log
}

func (r *rig) announce(address string) {
	r.w.deps.Heard.Heard(driver.Found{Serial: r.w.printer.Serial, Address: address}, r.clock.Now())
}

func TestAnAnnouncedAddressThatWorksIsLearnedAndWinsNextTime(t *testing.T) {
	r, log := addressRig(t, configured)
	r.announce(announced)
	r.run()
	s := r.session()
	if detail := r.state(StateConnected); !strings.Contains(detail, announced) {
		t.Fatalf("connected detail = %q, want the address", detail)
	}
	if got := r.w.deps.Book.Get(r.w.printer.Serial); got != announced {
		t.Fatalf("learned %q", got)
	}
	if !strings.Contains(log.String(), "printer 01P00A000000001 is now at "+announced) {
		t.Fatalf("log:\n%s", log.String())
	}
	// The announcement goes stale; the learned address still comes first.
	r.clock.add(2 * time.Hour)
	s.end(driver.ErrResnapshot)
	r.session()
	if got := r.drv.addresses(); !slices.Equal(got, []string{announced, announced}) {
		t.Fatalf("tried %v", got)
	}
	if n := strings.Count(log.String(), "is now at"); n != 1 {
		t.Fatalf("an address learned again is logged again:\n%s", log.String())
	}
}

func TestAnAnnouncedAddressThatFailsThePinIsSkipped(t *testing.T) {
	r, log := addressRig(t, configured)
	r.drv.at = func(address string) error {
		if address == announced {
			return &driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "cd"}
		}
		return nil
	}
	r.announce(announced)
	r.run()
	r.session()
	if detail := r.state(StateConnected); detail != "" {
		t.Fatalf("connected detail = %q at the configured address", detail)
	}
	if got := r.drv.addresses(); !slices.Equal(got, []string{announced, configured}) {
		t.Fatalf("tried %v", got)
	}
	if strings.Contains(r.details(), StateCertificateChanged) || r.w.deps.Book.Get(r.w.printer.Serial) != "" {
		t.Fatalf("reported %s; learned %q", r.details(), r.w.deps.Book.Get(r.w.printer.Serial))
	}
	if !strings.Contains(log.String(), "INFO") || !strings.Contains(log.String(), announced) {
		t.Fatalf("the skipped address is not logged:\n%s", log.String())
	}
	if strings.Contains(log.String(), "12345678") {
		t.Fatalf("the log shows the access code:\n%s", log.String())
	}
}

func TestALearnedAddressThatStopsAnsweringIsForgotten(t *testing.T) {
	r, _ := addressRig(t, configured)
	if err := r.w.deps.Book.Set(r.w.printer.Serial, announced, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	r.drv.at = func(address string) error {
		if address == announced {
			return errors.New("dial tcp 192.168.1.77:8883: connect: no route to host")
		}
		return nil
	}
	r.run()
	r.session()
	r.state(StateConnected)
	if got := r.drv.addresses(); !slices.Equal(got, []string{announced, configured}) {
		t.Fatalf("tried %v", got)
	}
	if got := r.w.deps.Book.Get(r.w.printer.Serial); got != "" {
		t.Fatalf("the configured address worked, and %q is still learned", got)
	}
}

func TestTheConfiguredAddressAnnouncedIsNotLearned(t *testing.T) {
	r, log := addressRig(t, configured)
	r.announce(configured)
	r.run()
	r.session()
	r.state(StateConnected)
	if got := r.drv.addresses(); !slices.Equal(got, []string{configured}) {
		t.Fatalf("tried %v", got)
	}
	if r.w.deps.Book.Get(r.w.printer.Serial) != "" || strings.Contains(log.String(), "is now at") {
		t.Fatalf("learned the configured address:\n%s", log.String())
	}
}

// With no configured address, an announced one that fails is not the
// printer's problem: anything can announce any serial. Run fails, and the
// supervisor tries again.
func TestAFailingAnnouncedAddressWithNoConfiguredOneIsRetried(t *testing.T) {
	r, _ := addressRig(t, "")
	r.drv.at = func(string) error { return &driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "cd"} }
	r.announce(announced)
	r.run()
	select {
	case err := <-r.done:
		r.cancel = nil
		if err == nil || driver.NeedsPerson(err) || !strings.Contains(err.Error(), announced) {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
	if strings.Contains(r.details(), StateCertificateChanged) {
		t.Fatalf("reported %s", r.details())
	}
}

func TestNoAddressWakesWhenThePrinterAnnouncesItself(t *testing.T) {
	r, _ := addressRig(t, "")
	r.run()
	r.state(StateNoAddress)
	r.announce(announced)
	r.session()
	if detail := r.state(StateConnected); !strings.Contains(detail, announced) {
		t.Fatalf("connected detail = %q", detail)
	}
	if got := r.w.deps.Book.Get(r.w.printer.Serial); got != announced {
		t.Fatalf("learned %q", got)
	}
}

// listeningDriver is a fake driver that is a driver.Listener: Listen
// passes on what the test sends.
type listeningDriver struct {
	*fakeDriver
	found chan driver.Found
}

func (d *listeningDriver) Listen(ctx context.Context, heard func(driver.Found)) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case f := <-d.found:
			heard(f)
		}
	}
}

func TestTheSetListensOnlyWhileItFollowsAPrinter(t *testing.T) {
	drv := &listeningDriver{fakeDriver: newFakeDriver(), found: make(chan driver.Found)}
	followed := config.Config{Printers: []config.Printer{{Serial: "01P00A000000001", PrinterID: printerID}}}
	names := func(ws []daemon.Worker) []string {
		var out []string
		for _, w := range ws {
			out = append(out, w.Name())
		}
		return out
	}
	heard := NewAnnouncements()
	for _, c := range []struct {
		set  *Set
		cfg  config.Config
		want []string
	}{
		{&Set{Driver: drv, Deps: Deps{Heard: heard}}, followed, []string{"printer/01P00A000000001", DiscoveryName}},
		{&Set{Driver: drv, Deps: Deps{Heard: heard}}, config.Config{Printers: []config.Printer{{Serial: "01P00A000000002"}}}, nil},
		{&Set{Driver: drv}, followed, []string{"printer/01P00A000000001"}},
		{&Set{Driver: newFakeDriver(), Deps: Deps{Heard: heard}}, followed, []string{"printer/01P00A000000001"}},
	} {
		if got := names(c.set.Workers(c.cfg)); !slices.Equal(got, c.want) {
			t.Errorf("workers = %v, want %v", got, c.want)
		}
	}
}

func TestTheDiscoveryPartFillsTheTable(t *testing.T) {
	drv := &listeningDriver{fakeDriver: newFakeDriver(), found: make(chan driver.Found)}
	heard := NewAnnouncements()
	set := &Set{Driver: drv, Deps: Deps{Heard: heard}}
	ws := set.Workers(config.Config{Printers: []config.Printer{{Serial: "01P00A000000001", PrinterID: printerID}}})
	disc := ws[len(ws)-1]
	if disc.Name() != DiscoveryName || disc.Fingerprint() != "" {
		t.Fatalf("part %q %q", disc.Name(), disc.Fingerprint())
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	states := make(chan string, 4)
	go func() { done <- disc.Run(ctx, func(state, _ string) { states <- state }) }()
	if s := <-states; s != StateListening {
		t.Fatalf("state %q", s)
	}
	drv.found <- driver.Found{Serial: "01P00A000000001", Address: announced}
	eventually(t, "the announcement in the table", func() bool {
		f, _, ok := heard.Fresh("01P00A000000001", time.Now())
		return ok && f.Address == announced
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v after cancel", err)
	}
}

// firstDevice runs the watcher until its first tray report and gives that
// report's device member, nil when it has none.
func firstDevice(t *testing.T, r *rig, firmware string) map[string]any {
	t.Helper()
	r.run()
	s := r.session()
	r.state(StateConnected)
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded), Firmware: firmware}
	eventually(t, "a tray report", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	device, _ := r.srv.seen("POST", "/ams")[0].Body["device"].(map[string]any)
	return device
}

func (r *rig) announceFacts(f driver.Found) {
	f.Serial = r.w.printer.Serial
	r.w.deps.Heard.Heard(f, r.clock.Now())
}

// The tray report carries what the printer announced from the address the
// watcher is connected to (docs/contracts/ams-sync.md, "The printer's
// device facts"), as Python's Bridge.device.
func TestTheTrayReportCarriesTheAnnouncedFacts(t *testing.T) {
	r, _ := addressRig(t, configured)
	r.announceFacts(driver.Found{Address: configured, Connection: "lan", Bound: "no", Firmware: "01.03.00.00"})
	device := firstDevice(t, r, "01.02.00.00")
	want := map[string]any{"firmware": "01.02.00.00", "connection": "lan", "bound": false, "announced_at": "2025-11-30T10:53:20Z"}
	if !maps.Equal(device, want) {
		t.Fatalf("device = %v, want %v (the session's firmware wins)", device, want)
	}
}

func TestTheAnnouncedFirmwareIsUsedOnlyWhenWellFormed(t *testing.T) {
	for _, c := range []struct {
		announced string
		want      map[string]any
	}{
		{"01.03.00.00", map[string]any{"firmware": "01.03.00.00", "bound": true, "announced_at": "2025-11-30T10:53:20Z"}},
		{"01.[2J09", map[string]any{"bound": true, "announced_at": "2025-11-30T10:53:20Z"}},
		{strings.Repeat("1", 33), map[string]any{"bound": true, "announced_at": "2025-11-30T10:53:20Z"}},
	} {
		r, _ := addressRig(t, configured)
		r.announceFacts(driver.Found{Address: configured, Bound: "yes", Firmware: c.announced})
		if device := firstDevice(t, r, ""); !maps.Equal(device, c.want) {
			t.Errorf("%q: device = %v, want %v", c.announced, device, c.want)
		}
		_ = r.stop()
	}
}

// Anything on the network can announce any serial: an announcement from
// another address than the connected one says nothing about the printer.
func TestAnAnnouncementFromAnotherAddressIsNotSent(t *testing.T) {
	r, _ := addressRig(t, configured)
	r.drv.at = func(address string) error {
		if address == announced {
			return &driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "cd"}
		}
		return nil
	}
	r.announceFacts(driver.Found{Address: announced, Connection: "cloud", Bound: "yes", Firmware: "09.00.00.00"})
	if device := firstDevice(t, r, ""); device != nil {
		t.Fatalf("device = %v", device)
	}
}

func TestAnAnnouncementOlderThanAnHourIsNotSent(t *testing.T) {
	r, _ := addressRig(t, configured)
	r.announceFacts(driver.Found{Address: configured, Connection: "lan", Bound: "no"})
	if device := firstDevice(t, r, "01.02.00.00"); device["connection"] != "lan" {
		t.Fatalf("device = %v", device)
	}
	r.clock.add(time.Hour)
	eventually(t, "the heartbeat report", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })
	device, _ := r.srv.seen("POST", "/ams")[1].Body["device"].(map[string]any)
	if want := map[string]any{"firmware": "01.02.00.00"}; !maps.Equal(device, want) {
		t.Fatalf("device = %v, want %v", device, want)
	}
}

// Something else answers TLS at the configured address now: its
// certificate is not the pinned one, or names another printer. The
// watcher waits for a person, but when the printer announces itself from
// an address not tried yet, it tries that one; the pin still guards the
// access code, and the address that works is learned.
func TestAMovedPrinterIsFoundFromAStuckState(t *testing.T) {
	for _, c := range []struct {
		state string
		err   error
	}{
		{StateCertificateChanged, &driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "cd"}},
		{StateWrongPrinter, fmt.Errorf("%w: the certificate at %s names \"X\"", driver.ErrWrongPrinter, configured)},
	} {
		t.Run(c.state, func(t *testing.T) {
			r, _ := addressRig(t, configured)
			r.drv.at = func(address string) error {
				if address == configured {
					return c.err
				}
				return nil
			}
			r.run()
			r.state(c.state)
			r.announce(announced)
			r.session()
			if detail := r.state(StateConnected); !strings.Contains(detail, announced) {
				t.Fatalf("connected detail = %q", detail)
			}
			if got := r.w.deps.Book.Get(r.w.printer.Serial); got != announced {
				t.Fatalf("learned %q", got)
			}
		})
	}
}

// While the printer has announced itself at another address, the person is
// not told to repin the certificate at the configured one: that may be
// another device's.
func TestAStuckWatcherWithAnAnnouncementElsewhereDoesNotSayRepin(t *testing.T) {
	r, _ := addressRig(t, configured)
	r.drv.at = func(address string) error {
		if address == configured {
			return &driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "cd"}
		}
		return errors.New("dial tcp: connection refused")
	}
	r.announce(announced)
	r.run()
	detail := r.state(StateCertificateChanged)
	if strings.Contains(detail, "--repin") || !strings.Contains(detail, "announced itself at "+announced) {
		t.Fatalf("detail = %q", detail)
	}
	if got := r.drv.addresses(); !slices.Equal(got, []string{announced, configured}) {
		t.Fatalf("tried %v", got)
	}
}

// A CA file that cannot be used is the printer's problem whatever its
// address: with no configured address, it is not reported as a missing one.
func TestABrokenCAFileIsReportedWithoutAConfiguredAddress(t *testing.T) {
	p := printerConfig()
	p.IP, p.CertSHA256, p.CAFile = "", "", filepath.Join(t.TempDir(), "ca.pem")
	r := newRig(t, p)
	r.w.deps.Heard = NewAnnouncements()
	r.announce(announced)
	r.run()
	if detail := r.state(StateCAFile); !strings.Contains(detail, "ca.pem") {
		t.Fatalf("detail = %q", detail)
	}
	if err := os.WriteFile(p.CAFile, []byte(goodCA), 0o600); err != nil {
		t.Fatal(err)
	}
	r.session()
	r.state(StateConnected)
}

// Addresses are compared as IP addresses: a configured 192.168.001.110 is
// the announced 192.168.1.110, tried once, never learned, and the facts
// announced from it are the printer's.
func TestAnAddressWrittenWithLeadingZerosIsTheSame(t *testing.T) {
	r, log := addressRig(t, "192.168.001.110")
	r.announceFacts(driver.Found{Address: configured, Connection: "lan"})
	device := firstDevice(t, r, "")
	if got := r.drv.addresses(); !slices.Equal(got, []string{configured}) {
		t.Fatalf("tried %v", got)
	}
	if r.w.deps.Book.Get(r.w.printer.Serial) != "" || strings.Contains(log.String(), "is now at") {
		t.Fatalf("learned the configured address:\n%s", log.String())
	}
	if device["connection"] != "lan" {
		t.Fatalf("device = %v", device)
	}
}

// A configured host name that answers is the configured address: what was
// learned is forgotten.
func TestAConfiguredHostNameThatAnswersForgetsTheLearnedAddress(t *testing.T) {
	r, _ := addressRig(t, "printer.lan")
	if err := r.w.deps.Book.Set(r.w.printer.Serial, announced, r.clock.Now()); err != nil {
		t.Fatal(err)
	}
	r.drv.at = func(address string) error {
		if address == announced {
			return errors.New("dial tcp 192.168.1.77:8883: connect: no route to host")
		}
		return nil
	}
	r.run()
	r.session()
	if detail := r.state(StateConnected); detail != "" {
		t.Fatalf("connected detail = %q", detail)
	}
	if got := r.w.deps.Book.Get(r.w.printer.Serial); got != "" {
		t.Fatalf("still learned %q", got)
	}
}

func TestSameAddress(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"192.168.1.110", "192.168.1.110", true},
		{"192.168.001.110", "192.168.1.110", true},
		{"192.168.1.007", "192.168.1.7", true},
		{"192.168.1.010", "192.168.1.10", false}, // octal 8 to getaddrinfo, decimal 10 to a person
		{"192.168.1.010", "192.168.1.8", false},
		{"::ffff:192.168.1.110", "192.168.1.110", true},
		{"FE80::1", "fe80::1", true},
		{"Printer.LAN", "printer.lan", true},
		{"printer.lan", "192.168.1.110", false},
		{"", "", false},
	} {
		if got := sameAddress(c.a, c.b); got != c.want {
			t.Errorf("sameAddress(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
