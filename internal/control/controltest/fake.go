// Package controltest is a fake daemon for tests: it serves the control
// socket at control.Path() and counts the pokes. In phase 1 it is the only
// server of the socket.
package controltest

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/layerdeck/cli/internal/control"
)

// FakeDaemon counts outbox.poke messages, and runs OnPoke's function for
// each before it answers.
type FakeDaemon struct {
	Path   string
	pokes  atomic.Int32
	mu     sync.Mutex
	onPoke func()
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
// test makes it send the outbox, as the phase 2 daemon will.
func (f *FakeDaemon) OnPoke(fn func()) {
	f.mu.Lock()
	f.onPoke = fn
	f.mu.Unlock()
}

// Start serves the socket until the test ends. On Windows the pipe is
// deferred to phase 2, so the test is skipped.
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
