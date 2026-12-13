package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
)

func pauseOn(t *testing.T, r *running, serial string, seconds int) {
	t.Helper()
	if err := control.Pause(context.Background(), netx.Dial(), r.socket, control.PauseTimeout, serial, seconds); err != nil {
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

	pauseOn(t, r, "A", 60)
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

	pauseOn(t, r, "A", 60) // a renewal changes nothing
	if w.starts("A") != 1 {
		t.Errorf("a renewal started A (%d starts)", w.starts("A"))
	}
	if err := control.Resume(context.Background(), netx.Dial(), r.socket, time.Second, "A"); err != nil {
		t.Fatal(err)
	}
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
