package daemon

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/update"
)

// runDaemon runs a daemon whose Run is expected to end by itself; done
// gets Run's error.
func runDaemon(t *testing.T, change func(*Options)) (*Daemon, chan error) {
	t.Helper()
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example"})
	client := api.NewClient("layerdeck/test", netx.Dial())
	ready := make(chan struct{})
	o := Options{Client: client, Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client),
		Version: "2.0.0-test", Stderr: io.Discard, Socket: socketPath(), Wait: quickWait,
		Executable: "/opt/layerdeck/layerdeck", QuietPoll: time.Millisecond,
		OnReady: func() { close(ready) }}
	if change != nil {
		change(&o)
	}
	d := New(o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ended := make(chan struct{})
	go func() {
		done <- d.Run(ctx)
		close(ended)
	}()
	t.Cleanup(func() {
		cancel()
		<-ended
	})
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("the daemon did not start: %v", err)
	}
	return d, done
}

// busyFor holds a job event for its first n looks, then lets go; released
// is set once it has.
type busyFor struct {
	n, looks atomic.Int32
	released atomic.Bool
}

func (b *busyFor) Workers(config.Config) []Worker { return []Worker{b} }
func (b *busyFor) Name() string                   { return "printer/H1" }
func (b *busyFor) Fingerprint() string            { return "h" }
func (b *busyFor) Holding() bool {
	if b.looks.Add(1) > b.n.Load() {
		b.released.Store(true)
		return false
	}
	return true
}
func (b *busyFor) Run(ctx context.Context, report func(state, detail string)) error {
	report("connected", "")
	<-ctx.Done()
	return nil
}

// daemon.restart, after an update: the daemon answers with the binary it
// runs, then stops its parts and Run ends with ErrRestart, for layerdeck
// run to start the new binary. The answer arrives before the stop.
func TestARestartEndsRunWithErrRestart(t *testing.T) {
	d, done := runDaemon(t, nil)
	info, err := control.Restart(context.Background(), netx.Dial(), d.o.Socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Now || info.Executable != "/opt/layerdeck/layerdeck" || info.Version != "2.0.0-test" {
		t.Errorf("answer %+v", info)
	}
	if err := <-done; !errors.Is(err, ErrRestart) {
		t.Errorf("Run: %v, want ErrRestart", err)
	}
	if st := d.Status(); st.Executable != "/opt/layerdeck/layerdeck" {
		t.Errorf("status executable %q", st.Executable)
	}
}

// A restart asked while a watcher holds a job event waits until it is in
// the outbox, and says how long it may wait.
func TestARestartWaitsForQuiet(t *testing.T) {
	busy := &busyFor{}
	busy.n.Store(1 << 30) // until the answer is in
	d, done := runDaemon(t, func(o *Options) { o.Watchers = busy; o.QuietWait = time.Hour })
	info, err := control.Restart(context.Background(), netx.Dial(), d.o.Socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if info.Now || info.WaitSeconds != 3600 {
		t.Errorf("answer %+v, want a wait of 3600 s", info)
	}
	busy.n.Store(busy.looks.Load() + 20) // twenty more looks
	if err := <-done; !errors.Is(err, ErrRestart) || !busy.released.Load() {
		t.Errorf("Run: %v, released %v", err, busy.released.Load())
	}
}

// After QuietWait the daemon restarts anyway, and logs what it cut off.
func TestARestartIsNotPutOffBeyondQuietWait(t *testing.T) {
	logx.KeepRecent(100)
	t.Cleanup(func() { logx.KeepRecent(0) })
	t.Cleanup(logx.SetOutput(io.Discard))
	busy := &busyFor{}
	busy.n.Store(1 << 30)
	d, done := runDaemon(t, func(o *Options) { o.Watchers = busy; o.QuietWait = time.Millisecond })
	if _, err := control.Restart(context.Background(), netx.Dial(), d.o.Socket, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, ErrRestart) || busy.released.Load() {
		t.Errorf("Run: %v, released %v", err, busy.released.Load())
	}
	lines, _ := logx.Recent(100, 0)
	if !strings.Contains(strings.Join(lines, "\n"), "restarts with the updated binary although a printer's job event waits in memory") {
		t.Errorf("log:\n%s", strings.Join(lines, "\n"))
	}
}

// An automatic update asks quiet again after its download, right before
// the restart, and waits for it with no bound: it never cuts off a job
// event.
func TestAnAutomaticUpdateRestartsOnlyWhenQuiet(t *testing.T) {
	busy := &busyFor{}
	busy.n.Store(30)
	_, done := runDaemon(t, func(o *Options) {
		o.Watchers = busy
		o.QuietWait = time.Millisecond // daemon.restart's bound, not the update's
		o.Update = func(context.Context, update.LookOptions) (string, error) { return "2.0.0-alpha.3", nil }
		save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	})
	if err := <-done; !errors.Is(err, ErrRestart) || !busy.released.Load() {
		t.Errorf("Run: %v, released %v", err, busy.released.Load())
	}
}
