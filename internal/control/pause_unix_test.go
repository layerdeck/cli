//go:build unix

package control

import (
	"context"
	"errors"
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

const lease = "00112233aabbccdd"

func (p *pauser) Pause(serial string, d time.Duration, id string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, fmt.Sprintf("pause %s %s %q", serial, d, id))
	if serial == "SLOW" {
		return lease, errors.New("the watcher did not stop")
	}
	return lease, nil
}

func (p *pauser) Resume(serial, id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.steps = append(p.steps, "resume "+serial+" "+id)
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

// A pause answers its lease; a renewal and the resume carry it.
func TestAPauseAndAResumeReachTheDaemon(t *testing.T) {
	p := servePauser(t)
	got, err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "01P00A000000001", 300, "")
	if err != nil || got != lease {
		t.Fatalf("lease %q, err %v", got, err)
	}
	if _, err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "01P00A000000001", 300, got); err != nil {
		t.Fatal(err)
	}
	if err := Resume(context.Background(), netx.Dial(), Path(), time.Second, "01P00A000000001", got); err != nil {
		t.Fatal(err)
	}
	want := `pause 01P00A000000001 5m0s "",pause 01P00A000000001 5m0s "` + lease + `",resume 01P00A000000001 ` + lease
	if got := strings.Join(p.steps, ","); got != want {
		t.Errorf("steps %q, want %q", got, want)
	}
}

// A watcher that did not stop in time is an error that still names the
// lease, so the caller can end it.
func TestAPauseThatDidNotTakeHoldStillAnswersItsLease(t *testing.T) {
	servePauser(t)
	got, err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "SLOW", 300, "")
	if err == nil || !strings.Contains(err.Error(), "the watcher did not stop") || got != lease {
		t.Errorf("lease %q, err %v", got, err)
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
		{Type: "printer.resume", Serial: "a b", Lease: lease},
		{Type: "printer.resume", Serial: "SN1"}, // a client from before leases
		{Type: "printer.resume", Serial: "SN1", Lease: "../x"},
		{Type: "printer.pause", Serial: "SN1", Seconds: 10, Lease: "ABCDEF0123456789"},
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
	_, err := Pause(context.Background(), netx.Dial(), Path(), time.Second, "SN1", 10, "")
	if err == nil || !strings.Contains(err.Error(), "does not step aside") {
		t.Errorf("err %v", err)
	}
}
