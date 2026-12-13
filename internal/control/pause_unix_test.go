//go:build unix

package control

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// pauser records each pause and resume it is asked for.
type pauser struct {
	counter
	mu    sync.Mutex
	steps []string
}

func (p *pauser) Pause(serial string, lease time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, fmt.Sprintf("pause %s %s", serial, lease))
}

func (p *pauser) Resume(serial string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, "resume "+serial)
}

func servePauser(t *testing.T) *pauser {
	t.Helper()
	p := &pauser{}
	srv, err := Listen(Path(), "daemon-run", p)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
	})
	return p
}

func TestAPauseAndAResumeReachTheDaemon(t *testing.T) {
	p := servePauser(t)
	if err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "01P00A000000001", 300); err != nil {
		t.Fatal(err)
	}
	if err := Resume(context.Background(), netx.Dial(), Path(), time.Second, "01P00A000000001"); err != nil {
		t.Fatal(err)
	}
	want := "pause 01P00A000000001 5m0s,resume 01P00A000000001"
	if got := strings.Join(p.steps, ","); got != want {
		t.Errorf("steps %q, want %q", got, want)
	}
}

// A serial that is not one, or a lease out of range, is refused before the
// daemon sees it.
func TestABadPauseIsRefused(t *testing.T) {
	p := servePauser(t)
	for _, m := range []Message{
		{Type: "printer.pause", Serial: "../x", Seconds: 10},
		{Type: "printer.pause", Serial: "", Seconds: 10},
		{Type: "printer.pause", Serial: "SN1", Seconds: 0},
		{Type: "printer.pause", Serial: "SN1", Seconds: MaxPause + 1},
		{Type: "printer.resume", Serial: "a b"},
	} {
		if _, err := Call(context.Background(), netx.Dial(), Path(), time.Second, m); err == nil {
			t.Errorf("%+v was taken", m)
		}
	}
	if len(p.steps) != 0 {
		t.Errorf("the daemon was asked %q", p.steps)
	}
}

// A daemon that cannot step aside says so; the caller goes on.
func TestADaemonWithoutPausesSaysSo(t *testing.T) {
	serve(t, Path(), -1)
	err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "SN1", 10)
	if err == nil || !strings.Contains(err.Error(), "does not step aside") {
		t.Errorf("err %v", err)
	}
}
