package daemon

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/update"
)

func on() *bool { b := true; return &b }

// holderSet is one printer whose watcher holds a job event while held is
// set.
type holderSet struct{ held *bool }

func (s holderSet) Workers(config.Config) []Worker { return []Worker{&holder{held: s.held}} }

type holder struct{ held *bool }

func (h *holder) Name() string        { return "printer/H1" }
func (h *holder) Fingerprint() string { return "h" }
func (h *holder) Holding() bool       { return *h.held }
func (h *holder) Run(ctx context.Context, report func(state, detail string)) error {
	report("connected", "")
	<-ctx.Done()
	return nil
}

func partNames(d *Daemon) []string {
	var names []string
	for _, p := range d.sup.States() {
		names = append(names, p.Name)
	}
	return names
}

func TestTheUpdatePartRunsOnlyWithAutoUpdateOn(t *testing.T) {
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example"})
	calls := make(chan struct{}, 10)
	fake := func(context.Context, func() bool) (string, error) { calls <- struct{}{}; return "", nil }
	r := start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) { o.Update = fake })
	if slices.Contains(partNames(r.d), UpdateName) {
		t.Errorf("an update part runs with auto_update unset: %v", partNames(r.d))
	}
	save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	reload(t, r)
	<-calls // the part starts and looks at once
	if !slices.Contains(partNames(r.d), UpdateName) {
		t.Errorf("no update part: %v", partNames(r.d))
	}
}

// A release installed: the daemon stops and Run ends with ErrRestart.
func TestAnInstalledUpdateRestartsTheDaemon(t *testing.T) {
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	client := api.NewClient("layerdeck/test", netx.Dial())
	d := New(Options{Client: client, Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client),
		Version: "2.0.0-alpha.2", Stderr: io.Discard, Socket: socketPath(), Wait: quickWait,
		Update: func(context.Context, func() bool) (string, error) { return "2.0.0-alpha.3", nil }})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := d.Run(ctx); !errors.Is(err, ErrRestart) {
		t.Errorf("Run: %v, want ErrRestart", err)
	}
}

// quiet is false while a watcher holds a job event in memory, or a flush
// runs; true otherwise.
func TestAnUpdateWaitsForQuiet(t *testing.T) {
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	held := false
	quiet := make(chan func() bool, 1)
	dir := filepath.Join(t.TempDir(), "outbox")
	start(t, dir, func(o *Options) {
		o.Watchers = holderSet{held: &held}
		o.UpdateEvery = time.Hour
		o.Update = func(_ context.Context, q func() bool) (string, error) {
			select {
			case quiet <- q:
			default:
			}
			return "", nil
		}
	})
	q := <-quiet
	if !q() {
		t.Error("not quiet with nothing held and no flush")
	}
	held = true
	if q() {
		t.Error("quiet while a watcher holds a job event")
	}
	held = false
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lock, err := fsx.TryLock(filepath.Join(dir, ".lock"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock() }()
	if q() {
		t.Error("quiet while the outbox flushes")
	}
}

// What the last look found is in the status, and a failed automatic
// update is a Problem with its fix.
func TestTheStatusShowsTheUpdateAndItsProblem(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	if err := update.WriteRecord(update.Record{CheckedAt: time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC),
		Channel: update.PreRelease, Latest: "2.0.0-alpha.3", Tested: []string{"linux"},
		Error: "layerdeck 2.0.0-alpha.3 could not be installed: disk full"}); err != nil {
		t.Fatal(err)
	}
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	st := statusOf(t, r)
	if st.Update.Latest != "2.0.0-alpha.3" || !slices.Equal(st.Update.Tested, []string{"linux"}) || !st.Update.AutoUpdate || st.Update.Channel != update.PreRelease {
		t.Errorf("update %+v", st.Update)
	}
	var found *control.Problem
	for i := range st.Problems {
		if st.Problems[i].ID == update.Failed {
			found = &st.Problems[i]
		}
	}
	if found == nil || !strings.Contains(found.Summary, "disk full") {
		t.Errorf("problems %+v", st.Problems)
	}
}
