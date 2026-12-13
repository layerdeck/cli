package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/netx"
)

func TestTheListenerComesBackAfterTheNetworkDrops(t *testing.T) {
	a := newAPI(t, "tok")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	a.setDown(true)
	a.cutStreams()
	eventually(t, "the listener retrying", func() bool { return statusOf(t, r).Listener.State == listen.StateRetrying })
	a.setDown(false)
	eventually(t, "the listener back", func() bool {
		return a.streamCount() >= 2 && statusOf(t, r).Listener.State == listen.StateConnected
	})
}

func TestARelinkToAnotherServerMovesTheStream(t *testing.T) {
	one, two := newAPI(t, "tok"), newAPI(t, "tok2")
	ownConfig(t)
	save(t, config.Config{Server: one.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the stream on the first server", func() bool { return one.streamCount() == 1 })

	save(t, config.Config{Server: two.url(), Token: "tok2"})
	reload(t, r)
	eventually(t, "the stream on the second server", func() bool {
		return two.streamCount() == 1 && statusOf(t, r).Listener.State == listen.StateConnected
	})
	putPrint(t, r.store, two.url(), "after")
	poke(t, r)
	eventually(t, "the print on the second server", func() bool { return slices.Equal(two.sent(), []string{"tok2 after"}) })
	if one.printTries() != 0 {
		t.Errorf("%d prints went to the old server", one.printTries())
	}
}

// A print saved while the daemon runs but the server is down stays in the
// outbox across a stop; the next daemon sends it as it starts. While no
// daemon runs, the hook's poke says so at once (and the hook sends the
// outbox itself, as phase 1 tests).
func TestItemsLeftByAStoppedDaemonGoOutAtTheNextStart(t *testing.T) {
	a := newAPI(t, "tok")
	a.setDown(true)
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	dir := filepath.Join(t.TempDir(), "outbox")
	first := start(t, dir, nil)
	putPrint(t, first.store, a.url(), "waiting")
	poke(t, first)
	eventually(t, "a failed try", func() bool { return a.printTries() >= 1 })
	first.stop()

	err := control.Poke(context.Background(), netx.Dial(), first.socket, control.PokeTimeout)
	if !errors.Is(err, control.ErrNoDaemon) {
		t.Errorf("a stopped daemon's socket: %v, want ErrNoDaemon", err)
	}

	a.setDown(false)
	second := start(t, dir, nil)
	// A retry the first daemon had on the wire when it stopped may still
	// reach the server: its answer was lost, so the item stayed and goes
	// again, and the server records a print once. Count it once here too.
	eventually(t, "the waiting print sent at start", func() bool {
		return slices.Equal(slices.Compact(a.sent()), []string{"tok waiting"}) && second.store.Count() == 0
	})
}

// fakeWatchers stands in for plan 2b: one worker per printer in the
// config, restarted when its address changes.
type fakeWatchers struct {
	mu      sync.Mutex
	started map[string]int
	live    map[string]bool
	fail    map[string]bool
	// hold keeps a printer's watcher running after it is asked to stop,
	// until its channel is closed; asked is closed when it is asked.
	hold  map[string]chan struct{}
	asked map[string]chan struct{}
}

func newWatchers() *fakeWatchers {
	return &fakeWatchers{started: map[string]int{}, live: map[string]bool{}, fail: map[string]bool{},
		hold: map[string]chan struct{}{}, asked: map[string]chan struct{}{}}
}

// slowStop makes serial's watcher, once asked to stop, keep running until
// release is called; asked is closed when it is asked.
func (f *fakeWatchers) slowStop(serial string) (asked <-chan struct{}, release func()) {
	hold, ask := make(chan struct{}), make(chan struct{})
	f.mu.Lock()
	f.hold[serial], f.asked[serial] = hold, ask
	f.mu.Unlock()
	var once sync.Once
	return ask, func() { once.Do(func() { close(hold) }) }
}

func (f *fakeWatchers) Workers(cfg config.Config) []Worker {
	var out []Worker
	for _, p := range cfg.Printers {
		out = append(out, &fakePrinter{f: f, serial: p.Serial, fp: p.IP})
	}
	return out
}

func (f *fakeWatchers) isLive(serial string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.live[serial]
}

func (f *fakeWatchers) starts(serial string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.started[serial]
}

type fakePrinter struct {
	f          *fakeWatchers
	serial, fp string
}

func (p *fakePrinter) Name() string        { return "printer/" + p.serial }
func (p *fakePrinter) Fingerprint() string { return p.fp }
func (p *fakePrinter) Run(ctx context.Context, report func(string, string)) error {
	p.f.mu.Lock()
	p.f.started[p.serial]++
	fail := p.f.fail[p.serial]
	p.f.live[p.serial] = !fail
	p.f.mu.Unlock()
	if fail {
		return errors.New("the printer did not answer on port 8883")
	}
	report("connected", "")
	<-ctx.Done()
	p.f.mu.Lock()
	hold, asked := p.f.hold[p.serial], p.f.asked[p.serial]
	delete(p.f.hold, p.serial)
	delete(p.f.asked, p.serial)
	p.f.mu.Unlock()
	if hold != nil {
		close(asked)
		<-hold
	}
	p.f.mu.Lock()
	p.f.live[p.serial] = false
	p.f.mu.Unlock()
	return nil
}

func TestPrintersComeAndGoWithTheConfig(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A watched", func() bool { return w.isLive("A") })

	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}, {Serial: "B", IP: "10.0.0.2"}}})
	reload(t, r)
	eventually(t, "B watched", func() bool { return w.isLive("B") })
	if w.starts("A") != 1 {
		t.Errorf("adding B restarted A (%d starts)", w.starts("A"))
	}

	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.9"}}})
	reload(t, r)
	eventually(t, "A restarted for its new address, and B gone", func() bool {
		return w.starts("A") == 2 && w.isLive("A") && !w.isLive("B")
	})
	// A restarted shows "starting" until it reports: wait for its report.
	var st control.Status
	eventually(t, "A connected again", func() bool {
		st = statusOf(t, r)
		return len(st.Printers) > 0 && st.Printers[0].State == "connected"
	})
	if len(st.Printers) != 1 || st.Printers[0].Name != "printer/A" || st.Printers[0].State != "connected" {
		t.Errorf("printers %+v", st.Printers)
	}
}

// A config that cannot be read (saved half-written, or broken by hand)
// changes the listener, which says so, and leaves the printer watchers
// running with the last good config's printers; a fixed config that
// changes nothing for them leaves them alone too.
func TestABrokenConfigKeepsThePrintersWatched(t *testing.T) {
	a := newAPI(t, "tok")
	w := newWatchers()
	ownConfig(t)
	good := config.Config{Server: a.url(), Token: "tok", Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}}
	save(t, good)
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A watched and the listener connected", func() bool {
		return w.isLive("A") && statusOf(t, r).Listener.State == listen.StateConnected
	})

	saved, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.Path(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	reload(t, r)
	eventually(t, "the listener on the config error", func() bool {
		return statusOf(t, r).Listener.State == listen.StateConfigError
	})
	st := statusOf(t, r)
	if !w.isLive("A") || w.starts("A") != 1 || len(st.Printers) != 1 || st.Printers[0].State != "connected" {
		t.Errorf("A after the config broke: live %v, %d starts, printers %+v", w.isLive("A"), w.starts("A"), st.Printers)
	}

	// Save refuses to overwrite a config it cannot read: put the bytes back.
	if err := os.WriteFile(config.Path(), saved, 0o600); err != nil {
		t.Fatal(err)
	}
	reload(t, r)
	eventually(t, "the listener back", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })
	if !w.isLive("A") || w.starts("A") != 1 {
		t.Errorf("A after the fix: live %v, %d starts", w.isLive("A"), w.starts("A"))
	}
}

// One printer failing never stops another printer or the listener.
func TestAFailingPrinterLeavesTheRestRunning(t *testing.T) {
	a := newAPI(t, "tok")
	w := newWatchers()
	w.fail["B"] = true
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok",
		Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}, {Serial: "B", IP: "10.0.0.2"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "B tried twice", func() bool { return w.starts("B") >= 2 })
	// B shows "starting" for a moment before each try: wait for a status
	// that has it failed, and check that one.
	var st control.Status
	eventually(t, "the listener connecting, A connected and B failed", func() bool {
		st = statusOf(t, r)
		return st.Listener.State == listen.StateConnected && len(st.Printers) == 2 &&
			st.Printers[0].State == "connected" && st.Printers[1].State == "failed"
	})
	if len(st.Printers) != 2 {
		t.Fatalf("printers %+v", st.Printers)
	}
	if a, b := st.Printers[0], st.Printers[1]; a.State != "connected" || b.State != "failed" || !strings.Contains(b.Detail, "8883") {
		t.Errorf("A %+v, B %+v", a, b)
	}
	if w.starts("A") != 1 {
		t.Errorf("B's failures restarted A (%d starts)", w.starts("A"))
	}
}
