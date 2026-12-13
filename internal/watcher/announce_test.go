package watcher

import (
	"context"
	"errors"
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
