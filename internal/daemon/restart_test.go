package daemon

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
)

// daemon.restart, after an update: the daemon answers, stops its parts
// and Run ends with ErrRestart, for layerdeck run to start the new binary.
func TestARestartEndsRunWithErrRestart(t *testing.T) {
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example"})
	client := api.NewClient("layerdeck/test", netx.Dial())
	ready := make(chan struct{})
	d := New(Options{Client: client, Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client),
		Version: "2.0.0-test", Stderr: io.Discard, Socket: socketPath(), Wait: quickWait,
		OnReady: func() { close(ready) }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon did not start: %v", err)
	}
	if err := control.Restart(context.Background(), netx.Dial(), d.o.Socket, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrRestart) {
		t.Errorf("Run: %v, want ErrRestart", err)
	}
}
