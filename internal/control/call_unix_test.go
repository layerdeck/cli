//go:build unix

package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/state"
)

func TestPathPrefersTheRuntimeFolder(t *testing.T) {
	if want := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "layerdeck", "control.sock"); Path() != want {
		t.Errorf("Path() = %q, want %q", Path(), want)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if want := filepath.Join(state.Dir(), "control.sock"); Path() != want {
		t.Errorf("without XDG_RUNTIME_DIR: %q, want %q", Path(), want)
	}
}

// full answers every question a daemon can be asked.
type full struct {
	pokes, reloads atomic.Int32
}

func (f *full) Poke()   { f.pokes.Add(1) }
func (f *full) Reload() { f.reloads.Add(1) }
func (f *full) Status() Status {
	return Status{Daemon: Running, Version: "2.0.0", Token: Set, Problems: []Problem{},
		Printers: []Part{{Name: "printer/01P00A000000001", State: "connected"}}}
}

func serveHandler(t *testing.T, h Handler) {
	t.Helper()
	srv, err := Listen(Path(), "daemon-run", h)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
}

func TestStatusReloadAndHandshakeReachTheDaemon(t *testing.T) {
	f := &full{}
	serveHandler(t, f)
	ctx := context.Background()
	st, err := GetStatus(ctx, netx.Dial(), Path(), CallTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if st.Daemon != Running || st.Token != Set || len(st.Printers) != 1 || st.Printers[0].State != "connected" {
		t.Errorf("status %+v", st)
	}
	if err := Reload(ctx, netx.Dial(), Path(), CallTimeout); err != nil || f.reloads.Load() != 1 {
		t.Errorf("reload: %v, %d reloads", err, f.reloads.Load())
	}
	hello, err := Call(ctx, netx.Dial(), Path(), CallTimeout, Message{})
	if err != nil || hello.Type != "handshake" || hello.RunID != "daemon-run" {
		t.Errorf("handshake %+v, %v", hello, err)
	}
}

func TestADaemonThatCannotAnswerSaysSo(t *testing.T) {
	serveHandler(t, &counter{})
	ctx := context.Background()
	if _, err := GetStatus(ctx, netx.Dial(), Path(), CallTimeout); err == nil || !strings.Contains(err.Error(), "does not report its status") {
		t.Errorf("status: %v", err)
	}
	if err := Reload(ctx, netx.Dial(), Path(), CallTimeout); err == nil || !strings.Contains(err.Error(), "does not read its config again") {
		t.Errorf("reload: %v", err)
	}
}

func TestCallWithNoDaemonIsErrNoDaemon(t *testing.T) {
	_, err := Call(context.Background(), netx.Dial(), filepath.Join(state.Dir(), "none.sock"), CallTimeout, Message{Type: "status.get"})
	if !errors.Is(err, ErrNoDaemon) {
		t.Errorf("err %v, want ErrNoDaemon", err)
	}
}
