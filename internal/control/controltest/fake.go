// Package controltest is a fake daemon for tests: it serves the control
// socket at control.Path(), counts the pokes and reloads, and answers
// status.get with the status a test sets.
package controltest

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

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

// Start serves the socket until the test ends. On Windows the pipe comes
// with Task 2 of plan 2c-1; until then the test is skipped there.
func Start(t testing.TB) *FakeDaemon {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the control pipe comes with the phase 2 daemon on Windows")
	}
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
