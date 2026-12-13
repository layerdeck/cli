package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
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
	eventually(t, "failed with its error", func() bool {
		p := partOf(s, "printer/A")
		return p.State == "failed" && strings.Contains(p.Detail, "boom")
	})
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

// slowToStop reports running, closes cancelled once its context ends, and
// then takes 100 ms to return.
func slowToStop(name, fp string, cancelled chan struct{}) *fakeWorker {
	return &fakeWorker{name: name, fp: fp, run: func(ctx context.Context, report func(string, string)) error {
		report("running", "")
		<-ctx.Done()
		close(cancelled)
		time.Sleep(100 * time.Millisecond)
		return nil
	}}
}

func TestStopDuringAReconcileLeavesNothingRunning(t *testing.T) {
	s := newSup(t)
	ctx := context.Background()
	cancelled := make(chan struct{})
	s.Reconcile(ctx, []Worker{slowToStop("a", "1", cancelled)})
	eventually(t, "a running", func() bool { return partOf(s, "a").State == "running" })

	a2 := &fakeWorker{name: "a", fp: "2"}
	reconciled := make(chan struct{})
	go func() { s.Reconcile(ctx, []Worker{a2}); close(reconciled) }()
	<-cancelled // the Reconcile now waits for the old a to end
	s.Stop()
	<-reconciled

	if got := s.States(); len(got) != 0 {
		t.Errorf("after Stop, states %+v", got)
	}
	if a2.starts.Load() != 0 && !a2.stopped.Load() {
		t.Error("the new a runs after Stop")
	}
	late := &fakeWorker{name: "late"}
	s.Reconcile(ctx, []Worker{late})
	if got := s.States(); len(got) != 0 {
		t.Errorf("a Reconcile after Stop started %+v", got)
	}
}

func TestOverlappingReconcilesLetTheLaterWin(t *testing.T) {
	s := newSup(t)
	ctx := context.Background()
	cancelled := make(chan struct{})
	s.Reconcile(ctx, []Worker{slowToStop("a", "1", cancelled)})
	eventually(t, "a running", func() bool { return partOf(s, "a").State == "running" })

	older := &fakeWorker{name: "a", fp: "2"}
	first := make(chan struct{})
	go func() { s.Reconcile(ctx, []Worker{older}); close(first) }()
	<-cancelled // the first Reconcile now waits for the old a to end
	later := &fakeWorker{name: "b"}
	second := make(chan struct{})
	go func() { s.Reconcile(ctx, []Worker{later}); close(second) }()
	<-first
	<-second

	if got := s.States(); len(got) != 1 || got[0].Name != "b" {
		t.Errorf("states %+v, want only b", got)
	}
	if older.starts.Load() != 0 && !older.stopped.Load() {
		t.Error("the older config's a still runs")
	}
}

func TestAnEndedContextDoesNotStopTheWorkers(t *testing.T) {
	s := newSup(t)
	ctx, cancel := context.WithCancel(context.Background())
	w := &fakeWorker{name: "a", fp: "1"}
	s.Reconcile(ctx, []Worker{w})
	eventually(t, "a running", func() bool { return partOf(s, "a").State == "running" })
	cancel()
	time.Sleep(50 * time.Millisecond)
	if w.stopped.Load() || partOf(s, "a").State != "running" {
		t.Fatalf("the end of Reconcile's ctx stopped a: %+v", partOf(s, "a"))
	}

	again := &fakeWorker{name: "a", fp: "1"}
	s.Reconcile(context.Background(), []Worker{again})
	if w.starts.Load() != 1 || w.stopped.Load() || again.starts.Load() != 0 {
		t.Errorf("a was replaced (%d starts, stopped %v; the new one %d starts)", w.starts.Load(), w.stopped.Load(), again.starts.Load())
	}
	if p := partOf(s, "a"); p.State != "running" {
		t.Errorf("part %+v", p)
	}
}

func TestAnEndedEntryIsStartedAnew(t *testing.T) {
	s := newSup(t)
	done := make(chan struct{})
	close(done)
	s.mu.Lock()
	s.running["a"] = &entry{worker: &fakeWorker{name: "a", fp: "1"}, cancel: func() {}, done: done, state: "stopped", since: time.Now()}
	s.mu.Unlock()

	fresh := &fakeWorker{name: "a", fp: "1"}
	s.Reconcile(context.Background(), []Worker{fresh})
	eventually(t, "the fresh a running", func() bool { return fresh.starts.Load() == 1 && partOf(s, "a").State == "running" })
}

func TestAPanicIsAFailure(t *testing.T) {
	s := newSup(t)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error { panic("kaboom") }}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "failed after a panic", func() bool {
		p := partOf(s, "a")
		return p.State == "failed" && strings.Contains(p.Detail, "it panicked (string)")
	})
}

func outOfRange(xs []int, i int) int { return xs[i] }

func TestARuntimePanicKeepsItsMessage(t *testing.T) {
	s := newSup(t)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error {
		_ = outOfRange(nil, 3)
		return nil
	}}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "failed with the runtime's message", func() bool {
		p := partOf(s, "a")
		return p.State == "failed" && strings.Contains(p.Detail, "it panicked: runtime error: index out of range")
	})
}

func TestReturningNilIsAFailure(t *testing.T) {
	s := newSup(t)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error { return nil }}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "two starts", func() bool { return w.starts.Load() >= 2 })
	eventually(t, "failed", func() bool {
		p := partOf(s, "a")
		return p.State == "failed" && strings.Contains(p.Detail, "it stopped by itself")
	})
}

func TestARestartedWorkerShowsStartingUntilItReports(t *testing.T) {
	s := newSup(t)
	var w *fakeWorker
	w = &fakeWorker{name: "a", run: func(ctx context.Context, _ func(string, string)) error {
		if w.starts.Load() == 1 {
			return errors.New("boom")
		}
		<-ctx.Done()
		return nil
	}}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "a second start", func() bool { return w.starts.Load() == 2 })
	if p := partOf(s, "a"); p.State != "starting" || p.Detail != "" {
		t.Errorf("part %+v, want starting", p)
	}
}

func TestBackoffDoublesUpToMax(t *testing.T) {
	var log strings.Builder
	restore := logx.SetOutput(&log)
	s := NewSupervisor(10*time.Millisecond, 40*time.Millisecond)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error { return errors.New("boom") }}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "six starts", func() bool { return w.starts.Load() >= 6 })
	s.Stop()
	restore()

	var waits []string
	for line := range strings.Lines(log.String()) {
		if _, wait, ok := strings.Cut(strings.TrimSpace(line), "a failed (boom); starting it again in "); ok {
			waits = append(waits, wait)
		}
	}
	want := []string{"10ms", "20ms", "40ms", "40ms", "40ms"}
	if len(waits) < len(want) || strings.Join(waits[:len(want)], " ") != strings.Join(want, " ") {
		t.Errorf("waits %v, want %v first", waits, want)
	}
}

func TestNewSupervisorMendsItsDurations(t *testing.T) {
	if s := NewSupervisor(0, 0); s.first != time.Second || s.max != time.Second {
		t.Errorf("NewSupervisor(0, 0): first %s, max %s", s.first, s.max)
	}
	if s := NewSupervisor(10*time.Millisecond, 5*time.Millisecond); s.first != 10*time.Millisecond || s.max != 10*time.Millisecond {
		t.Errorf("NewSupervisor(10ms, 5ms): first %s, max %s", s.first, s.max)
	}
}

// stuck reports running and never returns, whatever its context says,
// until release is closed.
func stuck(name, fp string, release chan struct{}) *fakeWorker {
	return &fakeWorker{name: name, fp: fp, run: func(_ context.Context, report func(string, string)) error {
		report("running", "")
		<-release
		return nil
	}}
}

// syncLog is a log a test reads while workers still write to it.
type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *syncLog {
	t.Helper()
	l := &syncLog{}
	t.Cleanup(logx.SetOutput(l))
	return l
}

// A worker that ignores its context cannot hang the daemon's shutdown:
// Stop says what it waits for, then gives up after its bound and names
// the worker.
func TestStopGivesUpOnAWorkerThatIgnoresItsContext(t *testing.T) {
	log := captureLog(t)
	release := make(chan struct{})
	defer close(release)
	s := NewSupervisor(10*time.Millisecond, 40*time.Millisecond)
	s.slowStop, s.stopLimit = 20*time.Millisecond, 100*time.Millisecond
	s.Reconcile(context.Background(), []Worker{stuck("printer/A", "", release), &fakeWorker{name: "listener"}})
	eventually(t, "A running", func() bool { return partOf(s, "printer/A").State == "running" })

	stopped := make(chan struct{})
	began := time.Now()
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop still waits for a worker that ignores its context")
	}
	if took := time.Since(began); took < 100*time.Millisecond {
		t.Errorf("Stop gave up after %s, before its bound", took)
	}
	out := log.String()
	for _, want := range []string{"waiting for printer/A to stop", "printer/A did not stop within 100ms"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "waiting for listener") {
		t.Errorf("the log names a worker that stopped at once:\n%s", out)
	}
}

// A Reconcile that replaces a worker which ignores its context waits,
// up to StopLimit, before it starts the replacement (two of one part must
// not run at once), and says so.
func TestReconcileSaysWhatItWaitsFor(t *testing.T) {
	log := captureLog(t)
	release := make(chan struct{})
	s := newSup(t)
	s.slowStop = 20 * time.Millisecond
	s.Reconcile(context.Background(), []Worker{stuck("printer/A", "1", release)})
	eventually(t, "A running", func() bool { return partOf(s, "printer/A").State == "running" })

	next := &fakeWorker{name: "printer/A", fp: "2"}
	done := make(chan struct{})
	go func() { s.Reconcile(context.Background(), []Worker{next}); close(done) }()
	eventually(t, "the wait logged", func() bool { return strings.Contains(log.String(), "waiting for printer/A to stop") })
	select {
	case <-done:
		t.Fatal("Reconcile started the new A while the old one runs")
	default:
	}
	close(release)
	<-done
	eventually(t, "the new A running", func() bool { return next.starts.Load() == 1 })
}

// A worker that ignores its context holds up neither a config change nor
// the shutdown waiting behind it for good: Reconcile gives up after the
// same bound as Stop, names the worker, and starts the replacement.
func TestReconcileGivesUpOnAWorkerThatIgnoresItsContext(t *testing.T) {
	log := captureLog(t)
	release := make(chan struct{})
	defer close(release)
	s := NewSupervisor(10*time.Millisecond, 40*time.Millisecond)
	s.slowStop, s.stopLimit = 20*time.Millisecond, 100*time.Millisecond
	s.Reconcile(context.Background(), []Worker{stuck("printer/A", "1", release)})
	eventually(t, "A running", func() bool { return partOf(s, "printer/A").State == "running" })

	next := &fakeWorker{name: "printer/A", fp: "2"}
	began := time.Now()
	reconciled, stopped := make(chan struct{}), make(chan struct{})
	go func() { s.Reconcile(context.Background(), []Worker{next}); close(reconciled) }()
	eventually(t, "the wait logged", func() bool { return strings.Contains(log.String(), "waiting for printer/A to stop") })
	go func() { s.Stop(); close(stopped) }() // Ctrl-C while the Reconcile waits
	for what, ch := range map[string]chan struct{}{"Reconcile": reconciled, "Stop": stopped} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s still waits for a worker that ignores its context", what)
		}
	}
	if took := time.Since(began); took < 100*time.Millisecond {
		t.Errorf("Reconcile gave up after %s, before its bound", took)
	}
	if out := log.String(); !strings.Contains(out, "printer/A did not stop within 100ms of being asked, so the daemon goes on without it") {
		t.Errorf("the log does not name the stuck worker:\n%s", out)
	}
	eventually(t, "the new A started", func() bool { return next.starts.Load() == 1 })
}

// A runtime panic's stack goes to the log: its frames hold no values.
func TestARuntimePanicLogsItsStack(t *testing.T) {
	log := captureLog(t)
	s := newSup(t)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error {
		_ = outOfRange(nil, 3)
		return nil
	}}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "the stack logged", func() bool {
		out := log.String()
		return strings.Contains(out, "a panicked: runtime error: index out of range") && strings.Contains(out, "outOfRange")
	})
}

// Any other panic's value could hold part of a request: neither it nor a
// stack is logged.
func TestAnOtherPanicLogsOnlyItsType(t *testing.T) {
	log := captureLog(t)
	s := newSup(t)
	w := &fakeWorker{name: "a", run: func(context.Context, func(string, string)) error { panic("kaboom-SECRET") }}
	s.Reconcile(context.Background(), []Worker{w})
	eventually(t, "two starts", func() bool { return w.starts.Load() >= 2 })
	s.Stop()
	if out := log.String(); strings.Contains(out, "kaboom-SECRET") || strings.Contains(out, "goroutine ") {
		t.Errorf("the log holds the panic's value or stack:\n%s", out)
	}
}

// liveWorker is a worker that also says what its printer does now.
type liveWorker struct {
	fakeWorker
	job *control.Job
}

func (w *liveWorker) Live() (*control.Job, []control.Slot) {
	return w.job, []control.Slot{{Slot: 0, State: "loaded", Material: "PLA"}}
}

// A worker that tells its live job and slots has them in its state.
func TestStatesCarryALiveJobAndSlots(t *testing.T) {
	s := newSup(t)
	pct := 40
	s.Reconcile(context.Background(), []Worker{&liveWorker{fakeWorker: fakeWorker{name: "printer/a"},
		job: &control.Job{Name: "benchy", Phase: "running", Percent: &pct}}, &fakeWorker{name: "listener"}})
	eventually(t, "running", func() bool { return partOf(s, "printer/a").State == "running" })
	got := partOf(s, "printer/a")
	if got.Job == nil || got.Job.Name != "benchy" || *got.Job.Percent != 40 || len(got.Slots) != 1 {
		t.Errorf("live part %+v", got)
	}
	if l := partOf(s, "listener"); l.Job != nil || l.Slots != nil {
		t.Errorf("the listener has a job: %+v", l)
	}
}
