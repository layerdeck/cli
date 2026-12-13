package daemon

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
)

// pauseOn takes a new lease on serial and returns it.
func pauseOn(t *testing.T, r *running, serial string, seconds int) string {
	t.Helper()
	lease, err := control.Pause(context.Background(), netx.Dial(), r.socket, control.PauseTimeout, serial, seconds, "")
	if err != nil {
		t.Fatal(err)
	}
	if lease == "" {
		t.Fatal("the pause answered no lease")
	}
	return lease
}

func resumeOn(t *testing.T, r *running, serial, lease string) {
	t.Helper()
	if err := control.Resume(context.Background(), netx.Dial(), r.socket, time.Second, serial, lease); err != nil {
		t.Fatal(err)
	}
}

func printerPart(st control.Status, name string) (control.Part, bool) {
	for _, p := range st.Printers {
		if p.Name == name {
			return p, true
		}
	}
	return control.Part{}, false
}

// A pause stops the printer's watcher before it is answered, shows the
// printer as paused without a problem, and leaves the other printers
// alone; a resume follows it again.
func TestAPauseStopsOnlyThatWatcherUntilTheResume(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}, {Serial: "B", IP: "10.0.0.2"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A and B watched", func() bool { return w.isLive("A") && w.isLive("B") })
	problems := len(statusOf(t, r).Problems)

	lease := pauseOn(t, r, "A", 60)
	if w.isLive("A") {
		t.Fatal("the pause was answered while A's watcher still ran")
	}
	st := statusOf(t, r)
	a, _ := printerPart(st, "printer/A")
	if a.State != StatePaused || a.Detail != PausedDetail {
		t.Errorf("A is %+v", a)
	}
	if len(st.Problems) != problems {
		t.Errorf("a pause raised a problem: %+v", st.Problems)
	}
	if !w.isLive("B") || w.starts("B") != 1 {
		t.Errorf("pausing A touched B: live %v, %d starts", w.isLive("B"), w.starts("B"))
	}

	// a renewal changes nothing
	if _, err := control.Pause(context.Background(), netx.Dial(), r.socket, control.PauseTimeout, "A", 60, lease); err != nil {
		t.Fatal(err)
	}
	if w.starts("A") != 1 {
		t.Errorf("a renewal started A (%d starts)", w.starts("A"))
	}
	resumeOn(t, r, "A", lease)
	eventually(t, "A followed again", func() bool {
		a, _ := printerPart(statusOf(t, r), "printer/A")
		return w.isLive("A") && w.starts("A") == 2 && a.State == "connected"
	})
}

// A lease nobody renews or resumes (a command that crashed) ends by
// itself.
func TestALeaseEndsByItself(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A watched", func() bool { return w.isLive("A") })
	pauseOn(t, r, "A", 1)
	if w.isLive("A") {
		t.Fatal("A still watched after the pause")
	}
	eventually(t, "A followed again after its lease", func() bool { return w.isLive("A") && w.starts("A") == 2 })
}

// A printer the daemon does not follow is answered at once.
func TestPausingAPrinterNotFollowedIsAnsweredAtOnce(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	began := time.Now()
	pauseOn(t, r, "Z", 60)
	if d := time.Since(began); d > pauseWait/2 {
		t.Errorf("took %s", d)
	}
	if _, ok := printerPart(statusOf(t, r), "printer/Z"); ok {
		t.Error("a part for Z appeared")
	}
}

// Each command holds a lease of its own: a short one never shortens a
// long one, ending one leaves the others, and one that runs out drops
// only itself.
func TestEachCommandHoldsItsOwnLease(t *testing.T) {
	d := New(Options{})
	capture, err := d.Pause("A", 1830*time.Second, "")
	if err != nil {
		t.Fatal(err)
	}
	once, err := d.Pause("A", 300*time.Second, "")
	if err != nil || once == capture {
		t.Fatalf("leases %q and %q, err %v", capture, once, err)
	}
	pausedAt := func(after time.Duration) []string {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.paused(time.Now().Add(after))
	}
	if got := pausedAt(400 * time.Second); !slices.Equal(got, []string{"A"}) {
		t.Errorf("400 s on, paused %q: the 300 s lease shortened the capture's", got)
	}
	d.mu.Lock()
	_, left := d.pauses["A"][capture]
	n := len(d.pauses["A"])
	d.mu.Unlock()
	if !left || n != 1 {
		t.Errorf("after the short lease ran out: capture's left %v, %d leases", left, n)
	}

	again, _ := d.Pause("A", 300*time.Second, "")
	d.Resume("A", again)
	if got := pausedAt(0); !slices.Equal(got, []string{"A"}) {
		t.Errorf("one command's resume ended another's pause: paused %q", got)
	}
	d.Resume("A", "ffffffffffffffff") // a lease that is not held changes nothing
	if got := pausedAt(0); !slices.Equal(got, []string{"A"}) {
		t.Errorf("an unknown lease ended the pause: paused %q", got)
	}
	d.Resume("A", capture)
	if got := pausedAt(0); len(got) != 0 {
		t.Errorf("no lease is left, yet paused %q", got)
	}
}

// A second command's resume does not wake the watcher while the first
// still uses the printer.
func TestAResumeLeavesAnotherCommandsPause(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}, {Serial: "B", IP: "10.0.0.2"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A and B watched", func() bool { return w.isLive("A") && w.isLive("B") })
	capture := pauseOn(t, r, "A", 60)
	once := pauseOn(t, r, "A", 60)
	resumeOn(t, r, "A", once)
	// Pausing B returns after a reconcile that saw the resume.
	pauseOn(t, r, "B", 60)
	a, _ := printerPart(statusOf(t, r), "printer/A")
	if w.isLive("A") || w.starts("A") != 1 || a.State != StatePaused {
		t.Fatalf("A followed again while the capture runs: live %v, %d starts, %+v", w.isLive("A"), w.starts("A"), a)
	}
	resumeOn(t, r, "A", capture)
	eventually(t, "A followed again", func() bool { return w.isLive("A") && w.starts("A") == 2 })
}

// A watcher that takes a while to stop holds its connection until it
// has: the pause is answered only after that.
func TestAPauseWaitsForASlowWatcherToStop(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Watchers = w })
	eventually(t, "A watched", func() bool { return w.isLive("A") })
	asked, release := w.slowStop("A")
	t.Cleanup(release)
	go func() {
		<-asked
		release()
	}()
	pauseOn(t, r, "A", 60)
	if w.isLive("A") {
		t.Fatal("the pause was answered while A's watcher still ran")
	}
}

// A watcher that does not stop within the wait is a clear error, and the
// lease is still answered so that its command can end it.
func TestAPauseSaysWhenTheWatcherDidNotStop(t *testing.T) {
	w := newWatchers()
	ownConfig(t)
	save(t, config.Config{Printers: []config.Printer{{Serial: "A", IP: "10.0.0.1"}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) {
		o.Watchers = w
		o.PauseWait = 200 * time.Millisecond
	})
	eventually(t, "A watched", func() bool { return w.isLive("A") })
	_, release := w.slowStop("A")
	t.Cleanup(release)
	lease, err := control.Pause(context.Background(), netx.Dial(), r.socket, control.PauseTimeout, "A", 60, "")
	if err == nil || !strings.Contains(err.Error(), "the watcher of printer A did not stop within 200ms") || lease == "" {
		t.Errorf("lease %q, err %v", lease, err)
	}
	if !w.isLive("A") {
		t.Error("A stopped after all; the test proves nothing")
	}
}
