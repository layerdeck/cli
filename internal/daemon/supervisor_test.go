package daemon

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
)

// fakeWorker runs until its context ends, unless run says otherwise.
type fakeWorker struct {
	name, fp string
	starts   atomic.Int32
	stopped  atomic.Bool
	run      func(ctx context.Context, report func(string, string)) error
}

func (w *fakeWorker) Name() string        { return w.name }
func (w *fakeWorker) Fingerprint() string { return w.fp }
func (w *fakeWorker) Run(ctx context.Context, report func(string, string)) error {
	w.starts.Add(1)
	if w.run != nil {
		return w.run(ctx, report)
	}
	report("running", "")
	<-ctx.Done()
	w.stopped.Store(true)
	return nil
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 5 s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func partOf(s *Supervisor, name string) control.Part {
	for _, p := range s.States() {
		if p.Name == name {
			return p
		}
	}
	return control.Part{}
}

func newSup(t *testing.T) *Supervisor {
	t.Helper()
	s := NewSupervisor(10*time.Millisecond, 40*time.Millisecond)
	t.Cleanup(s.Stop)
	return s
}

func TestAFailingWorkerIsStartedAgain(t *testing.T) {
	s := newSup(t)
	w := &fakeWorker{name: "printer/A", run: func(context.Context, func(string, string)) error { return errors.New("boom") }}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "three starts", func() bool { return w.starts.Load() >= 3 })
	if p := partOf(s, "printer/A"); p.State != "failed" || !strings.Contains(p.Detail, "boom") {
		t.Errorf("part %+v", p)
	}
}

// One part failing never stops the others.
func TestAPanicStopsOnlyItsWorker(t *testing.T) {
	s := newSup(t)
	bad := &fakeWorker{name: "printer/A", run: func(context.Context, func(string, string)) error { panic("kaboom") }}
	good := &fakeWorker{name: "listener"}
	s.Reconcile(context.Background(), []Worker{bad, good})
	eventually(t, "the bad worker restarted", func() bool { return bad.starts.Load() >= 2 })
	eventually(t, "the good worker running", func() bool { return partOf(s, "listener").State == "running" })
	if good.starts.Load() != 1 {
		t.Errorf("the good worker started %d times", good.starts.Load())
	}
	if p := partOf(s, "printer/A"); strings.Contains(p.Detail, "kaboom") {
		t.Errorf("a panic's value reached the status: %q", p.Detail)
	}
}

func TestReconcileKeepsReplacesAndStops(t *testing.T) {
	s := newSup(t)
	ctx := context.Background()
	a := &fakeWorker{name: "a", fp: "1"}
	b := &fakeWorker{name: "b", fp: "1"}
	s.Reconcile(ctx, []Worker{a, b})
	eventually(t, "both running", func() bool { return partOf(s, "a").State == "running" && partOf(s, "b").State == "running" })

	b2 := &fakeWorker{name: "b", fp: "2"}
	s.Reconcile(ctx, []Worker{&fakeWorker{name: "a", fp: "1"}, b2})
	if !b.stopped.Load() {
		t.Error("the old b still runs")
	}
	eventually(t, "the new b running", func() bool { return b2.starts.Load() == 1 })
	if a.starts.Load() != 1 || a.stopped.Load() {
		t.Errorf("a was restarted (%d starts, stopped %v)", a.starts.Load(), a.stopped.Load())
	}

	s.Reconcile(ctx, []Worker{b2})
	if !a.stopped.Load() {
		t.Error("a still runs")
	}
	if got := s.States(); len(got) != 1 || got[0].Name != "b" {
		t.Errorf("states %+v", got)
	}
}

func TestStopWaitsForEveryWorker(t *testing.T) {
	s := NewSupervisor(10*time.Millisecond, 40*time.Millisecond)
	var done atomic.Bool
	slow := &fakeWorker{name: "slow", run: func(ctx context.Context, report func(string, string)) error {
		report("running", "")
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond)
		done.Store(true)
		return nil
	}}
	s.Reconcile(context.Background(), []Worker{slow})
	eventually(t, "running", func() bool { return partOf(s, "slow").State == "running" })
	s.Stop()
	if !done.Load() {
		t.Error("Stop returned before the worker ended")
	}
}

func TestStatesAreSortedAndSayWhenTheyChanged(t *testing.T) {
	s := newSup(t)
	s.Reconcile(context.Background(), []Worker{&fakeWorker{name: "z"}, &fakeWorker{name: "a"}})
	eventually(t, "both running", func() bool { return partOf(s, "a").State == "running" && partOf(s, "z").State == "running" })
	got := s.States()
	if got[0].Name != "a" || got[1].Name != "z" {
		t.Errorf("order %v", got)
	}
	if _, err := time.Parse(time.RFC3339, got[0].Since); err != nil {
		t.Errorf("since %q: %v", got[0].Since, err)
	}
}
