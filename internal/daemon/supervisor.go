package daemon

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/telemetry"
)

// Worker is one part of the daemon the supervisor keeps running: the
// listener, the outbox loop, or a printer's watcher.
type Worker interface {
	// Name is unique among the workers: "listener", "outbox",
	// "printer/<serial>".
	Name() string
	// Fingerprint changes when a new config needs this worker restarted.
	// It stays in memory: it is never shown or sent.
	Fingerprint() string
	// Run works until ctx ends, and tells report each change of its
	// state. Returning before ctx ends, with an error or without, is a
	// failure: the supervisor starts it again after a backoff. Run must
	// not call report after it has returned (from a goroutine it left
	// behind, say): that would overwrite the state the supervisor set.
	Run(ctx context.Context, report func(state, detail string)) error
}

// LiveWorker is a Worker that also says what its printer does now: the
// job on it and what its slots hold. Live must be safe to call while Run
// runs.
type LiveWorker interface {
	Worker
	Live() (*control.Job, []control.Slot)
}

// The states the supervisor itself gives a worker; the worker reports
// its own in between.
const (
	// StateStarting: started, or started again after a failure, and not
	// yet reporting.
	StateStarting = "starting"
	// StateFailed: Run returned or panicked; its detail says why and when
	// the worker is started again.
	StateFailed = "failed"
	// StateStopped: asked to stop, by a config change or the daemon's
	// shutdown.
	StateStopped = "stopped"
)

// How long a stopping worker may take. A worker that ignores its context
// would otherwise hold up a config change, or the daemon's shutdown, for
// good.
const (
	// SlowStop is when the supervisor logs that it still waits for a
	// worker to stop.
	SlowStop = 3 * time.Second
	// StopLimit is when Stop or Reconcile gives up on a worker and goes on
	// without it, so that a stuck worker never blocks a config change or
	// the daemon's shutdown (Ctrl-C). Until then, Reconcile does not start
	// a worker's replacement, so two of one part run at once only after a
	// worker has ignored its context this long.
	StopLimit = 10 * time.Second
)

// Supervisor keeps each worker running, apart from the others: one that
// fails or panics is started again, from first doubling to max, and never
// stops the rest.
type Supervisor struct {
	first, max time.Duration
	// slowStop and stopLimit are SlowStop and StopLimit; tests shorten
	// them.
	slowStop, stopLimit time.Duration
	// reconcile is held for a whole Reconcile and for Stop, so that two
	// calls never interleave: the later one always has the last word.
	reconcile sync.Mutex
	closed    bool // set by Stop; guarded by reconcile
	// mu guards running, stopping and each entry's state, detail and
	// since.
	mu      sync.Mutex
	running map[string]*entry
	// stopping is the workers asked to stop that may not have ended yet,
	// by name: one Reconcile gave up on may still run.
	stopping map[string][]*entry
	// failures is how often each worker, by name, failed since the
	// supervisor was made, and when last: a health report's restarts.
	failures map[string]failure
}

type failure struct {
	count int
	last  time.Time
}

type entry struct {
	worker Worker
	cancel context.CancelFunc
	done   chan struct{}
	state  string
	detail string
	since  time.Time
}

// ended reports whether e's worker has stopped for good.
func (e *entry) ended() bool {
	select {
	case <-e.done:
		return true
	default:
		return false
	}
}

// NewSupervisor waits first after a failure, doubling up to max. A first
// of zero or less waits 1 s; a max below first is first.
func NewSupervisor(first, max time.Duration) *Supervisor {
	if first <= 0 {
		first = time.Second
	}
	if max < first {
		max = first
	}
	return &Supervisor{first: first, max: max, slowStop: SlowStop, stopLimit: StopLimit,
		running: map[string]*entry{}, stopping: map[string][]*entry{}, failures: map[string]failure{}}
}

// Reconcile makes the running workers want: a worker whose name and
// fingerprint are unchanged keeps running, one whose fingerprint changed
// is stopped and started anew, a new one is started, and one not in want
// is stopped. It returns once the stopped ones have ended, or after
// StopLimit, when it logs the ones that have not and goes on. When two
// names repeat in want, the first one counts.
//
// ctx gives the workers its values only: its end does not stop them. Only
// a later Reconcile or Stop does. After Stop, Reconcile does nothing.
func (s *Supervisor) Reconcile(ctx context.Context, want []Worker) {
	s.reconcile.Lock()
	defer s.reconcile.Unlock()
	if s.closed {
		return
	}
	base := context.WithoutCancel(ctx)
	keep := map[string]Worker{}
	for _, w := range want {
		if _, dup := keep[w.Name()]; !dup {
			keep[w.Name()] = w
		}
	}
	s.mu.Lock()
	var stop []*entry
	for name, e := range s.running {
		if w, ok := keep[name]; !ok || w.Fingerprint() != e.worker.Fingerprint() || e.ended() {
			stop = append(stop, e)
			delete(s.running, name)
			s.stopping[name] = append(s.stopping[name], e)
		}
	}
	for name := range s.stopping {
		s.pruneStopping(name)
	}
	s.mu.Unlock()
	for _, e := range stop {
		e.cancel()
	}
	giveUp := time.Now().Add(s.stopLimit)
	for _, e := range stop {
		s.await(e, giveUp, "the daemon goes on without it")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range want {
		if _, ok := s.running[w.Name()]; ok {
			continue
		}
		wctx, cancel := context.WithCancel(base)
		e := &entry{worker: w, cancel: cancel, done: make(chan struct{}), state: StateStarting, since: time.Now()}
		s.running[w.Name()] = e
		go s.keep(wctx, e)
	}
}

// keep runs e's worker until ctx ends, starting it again after each
// failure.
func (s *Supervisor) keep(ctx context.Context, e *entry) {
	defer close(e.done)
	backoff := s.first
	for {
		began := time.Now()
		err := s.runOnce(ctx, e)
		if ctx.Err() != nil {
			s.set(e, StateStopped, "")
			return
		}
		if err == nil {
			err = errors.New("it stopped by itself")
		}
		if time.Since(began) >= time.Minute {
			backoff = s.first // it ran a while: this is a new failure, not the same one
		}
		s.failed(e)
		s.set(e, StateFailed, fmt.Sprintf("%v; starting it again in %s", err, backoff))
		logx.Warnf("%s failed (%v); starting it again in %s", e.worker.Name(), err, backoff)
		t := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			t.Stop()
			s.set(e, StateStopped, "")
			return
		case <-t.C:
		}
		s.set(e, StateStarting, "")
		backoff = min(backoff*2, s.max)
	}
}

// runOnce runs the worker once and turns a panic into an error. A panic's
// value is kept only when the Go runtime raised it: anything else could
// hold part of a request. A runtime panic's stack goes to the log too: its
// frames name functions, files and lines, never a value. The panic is a
// crash report unless the config turns them off (telemetry.Capture).
func (s *Supervisor) runOnce(ctx context.Context, e *entry) (err error) {
	defer func() {
		if r := recover(); r != nil {
			telemetry.Capture(Kind(e.worker.Name()), r)
			if re, ok := r.(runtime.Error); ok {
				err = fmt.Errorf("it panicked: %s", re.Error())
				logx.Errorf("%s panicked: %s\n%s", e.worker.Name(), re.Error(), debug.Stack())
			} else {
				err = fmt.Errorf("it panicked (%T)", r)
			}
		}
	}()
	return e.worker.Run(ctx, func(state, detail string) { s.set(e, state, detail) })
}

// failed counts a failure of e's worker.
func (s *Supervisor) failed(e *entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.failures[e.worker.Name()]
	f.count++
	f.last = time.Now()
	s.failures[e.worker.Name()] = f
}

// Kind is a worker's kind, its name without what follows a slash:
// "printer" for "printer/<serial>". It is what a report names.
func Kind(name string) string {
	kind, _, _ := strings.Cut(name, "/")
	return kind
}

// WorkerHealth is one running worker as a health report sees it: its
// supervisor state, and its failures since the supervisor was made.
type WorkerHealth struct {
	Name        string
	State       string
	Restarts    int
	LastFailure time.Time
}

// Health is each running worker's health, sorted by name.
func (s *Supervisor) Health() []WorkerHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]WorkerHealth, 0, len(s.running))
	for name, e := range s.running {
		f := s.failures[name]
		out = append(out, WorkerHealth{Name: name, State: e.state, Restarts: f.count, LastFailure: f.last})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func (s *Supervisor) set(e *entry, state, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.state != state {
		e.since = time.Now()
	}
	e.state, e.detail = state, detail
}

// States is each running worker's state, sorted by name.
func (s *Supervisor) States() []control.Part {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]control.Part, 0, len(s.running))
	for name, e := range s.running {
		p := control.Part{Name: name, State: e.state, Detail: e.detail, Since: e.since.UTC().Format(time.RFC3339)}
		if l, ok := e.worker.(LiveWorker); ok {
			p.Job, p.Slots = l.Live()
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Stopping reports whether a worker named name was asked to stop and has
// not ended yet: its replacement may not run, but it still works.
func (s *Supervisor) Stopping(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneStopping(name)
}

// pruneStopping forgets name's stopping workers that have ended, and
// reports whether one is left. Called with s.mu held.
func (s *Supervisor) pruneStopping(name string) bool {
	left := slices.DeleteFunc(s.stopping[name], (*entry).ended)
	if len(left) == 0 {
		delete(s.stopping, name)
		return false
	}
	s.stopping[name] = left
	return true
}

// Stop stops every worker and returns once each has ended. A Reconcile
// under way finishes first; one called later does nothing. Stop may be
// called more than once.
func (s *Supervisor) Stop() {
	s.reconcile.Lock()
	defer s.reconcile.Unlock()
	s.closed = true
	s.mu.Lock()
	all := make([]*entry, 0, len(s.running))
	for name, e := range s.running {
		all = append(all, e)
		delete(s.running, name)
	}
	s.mu.Unlock()
	for _, e := range all {
		e.cancel()
	}
	giveUp := time.Now().Add(s.stopLimit)
	for _, e := range all {
		s.await(e, giveUp, "the daemon stops without it")
	}
}

// await waits for e's worker, already asked to stop, to end. Past
// slowStop it logs what it waits for. At giveUp it stops waiting and logs
// that, ending with then (what the daemon does next); it then returns
// false.
func (s *Supervisor) await(e *entry, giveUp time.Time, then string) bool {
	slow := time.NewTimer(s.slowStop)
	defer slow.Stop()
	limit := time.NewTimer(time.Until(giveUp))
	defer limit.Stop()
	for {
		select {
		case <-e.done:
			return true
		case <-slow.C:
			logx.Warnf("waiting for %s to stop: it was asked %s ago and is still running", e.worker.Name(), s.slowStop)
		case <-limit.C:
			logx.Warnf("%s did not stop within %s of being asked, so %s; "+
				"if this happens again, keep the log and report it, as this part is stuck", e.worker.Name(), s.stopLimit, then)
			return false
		}
	}
}
