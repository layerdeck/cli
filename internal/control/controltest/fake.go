// Package controltest is a fake daemon for tests: it serves the control
// socket at control.Path(), counts the pokes and reloads, records the
// pauses and resumes, and answers status.get with the status a test sets.
package controltest

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
)

// FakeDaemon counts outbox.poke and config.reload messages, and runs
// OnPoke's function for each poke before it answers.
type FakeDaemon struct {
	Path    string
	pokes   atomic.Int32
	reloads atomic.Int32
	mu      sync.Mutex
	onPoke  func()
	status  control.Status
	steps   []string
	stuck   error

	restartInfo control.RestartInfo
	restarted   *control.Status
}

// Poke is the control.Handler method.
func (f *FakeDaemon) Poke() {
	f.mu.Lock()
	fn := f.onPoke
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
	f.pokes.Add(1)
}

// Pokes is how many pokes arrived.
func (f *FakeDaemon) Pokes() int { return int(f.pokes.Load()) }

// OnPoke sets what the fake does on each poke, before it answers ok: a
// test makes it send the outbox, as the daemon does.
func (f *FakeDaemon) OnPoke(fn func()) {
	f.mu.Lock()
	f.onPoke = fn
	f.mu.Unlock()
}

// Reload is the control.ReloadHandler method.
func (f *FakeDaemon) Reload() { f.reloads.Add(1) }

// Reloads is how many config.reload messages arrived.
func (f *FakeDaemon) Reloads() int { return int(f.reloads.Load()) }

// Status is the control.StatusHandler method: what SetStatus set.
func (f *FakeDaemon) Status() control.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

// SetStatus sets what status.get answers.
func (f *FakeDaemon) SetStatus(s control.Status) {
	f.mu.Lock()
	f.status = s
	f.mu.Unlock()
}

// Lease is the lease id the fake answers every printer.pause with.
const Lease = "0123456789abcdef"

// Pause is the control.PauseHandler method: it records "pause SERIAL
// SECONDS", or "renew SERIAL SECONDS" when the lease is given, and answers
// Lease.
func (f *FakeDaemon) Pause(serial string, lease time.Duration, id string) (string, error) {
	verb := "pause"
	if id != "" {
		verb = "renew"
	}
	f.record(fmt.Sprintf("%s %s %d", verb, serial, int(lease/time.Second)))
	f.mu.Lock()
	defer f.mu.Unlock()
	return Lease, f.stuck
}

// SetPauseError makes every pause answer err with its lease, as a daemon
// whose watcher did not stop in time does.
func (f *FakeDaemon) SetPauseError(err error) {
	f.mu.Lock()
	f.stuck = err
	f.mu.Unlock()
}

// Resume is the control.PauseHandler method: it records "resume SERIAL",
// and "resume SERIAL LEASE" for a lease that is not the fake's.
func (f *FakeDaemon) Resume(serial, id string) {
	step := "resume " + serial
	if id != Lease {
		step += " " + id
	}
	f.record(step)
}

func (f *FakeDaemon) record(step string) {
	f.mu.Lock()
	f.steps = append(f.steps, step)
	f.mu.Unlock()
}

// Steps is every pause and resume, in order.
func (f *FakeDaemon) Steps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.steps...)
}

// Start serves the socket (the pipe on Windows) until the test ends.
func Start(t testing.TB) *FakeDaemon {
	t.Helper()
	f := &FakeDaemon{Path: control.Path()}
	srv, err := control.Listen(f.Path, "fake-daemon", f)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
	return f
}
