package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
)

// Two updates at once, each adding a printer: both land, as each loads
// what the other saved.
func TestTwoUpdatesAtOnceBothLand(t *testing.T) {
	useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		wg.Go(func() {
			errs <- Update(func(c *Config) (bool, error) {
				c.Printers = append(c.Printers, Printer{Serial: fmt.Sprintf("S%d", i)})
				return true, nil
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	c := mustLoad(t)
	var got []string
	for _, p := range c.Printers {
		got = append(got, p.Serial)
	}
	slices.Sort(got)
	if want := []string{"S0", "S1", "S2", "S3", "S4", "S5", "S6", "S7"}; !slices.Equal(got, want) {
		t.Errorf("printers %v, want %v", got, want)
	}
	if c.Server != "https://a.example" {
		t.Errorf("server %q", c.Server)
	}
}

// An update that changes nothing does not write the config.
func TestAnUpdateThatChangesNothingDoesNotWrite(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if err := Update(func(*Config) (bool, error) { return false, nil }); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); !st.ModTime().Equal(old) {
		t.Errorf("the config was written at %v", st.ModTime())
	}
}

// An error from the change is returned and nothing is written.
func TestAFailedChangeIsNotSaved(t *testing.T) {
	useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("boom")
	err := Update(func(c *Config) (bool, error) {
		c.Server = "https://b.example"
		return true, boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Update = %v", err)
	}
	if c := mustLoad(t); c.Server != "https://a.example" {
		t.Errorf("server %q", c.Server)
	}
}

// A read-only config is refused before the change runs, and stays as it
// was.
func TestAReadOnlyConfigIsRefusedByUpdate(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{Server: "https://a.example"}); err != nil {
		t.Fatal(err)
	}
	chmodReadOnly(t, path)
	before, _ := os.ReadFile(path)
	ran := false
	err := Update(func(c *Config) (bool, error) {
		ran = true
		c.Server = "https://b.example"
		return true, nil
	})
	var ro *ReadOnlyError
	if !errors.As(err, &ro) || ran {
		t.Fatalf("Update = %v (ran %v)", err, ran)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("the config changed: %s", after)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lock file was made beside a read-only config: %v", err)
	}
}

// A config that cannot be read is never overwritten by an update.
func TestABrokenConfigIsRefusedByUpdate(t *testing.T) {
	path := useTempPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Update(func(*Config) (bool, error) { return true, nil })
	if err == nil {
		t.Fatal("Update of a broken config succeeded")
	}
	if raw, _ := os.ReadFile(path); string(raw) != "{not json" {
		t.Errorf("the config was overwritten: %s", raw)
	}
}

// Another process holding the lock makes Update wait, then fail with an
// error that names the config and what to do.
func TestAHeldLockMakesUpdateWaitThenFail(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{}); err != nil {
		t.Fatal(err)
	}
	restore := lockWait
	lockWait = 200 * time.Millisecond
	t.Cleanup(func() { lockWait = restore })
	held, err := fsx.LockForeign(path+".lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Unlock() })
	started := time.Now()
	err = Update(func(*Config) (bool, error) { return true, nil })
	if waited := time.Since(started); waited < 150*time.Millisecond {
		t.Errorf("Update gave up after %v, without waiting", waited)
	}
	if !errors.Is(err, fsx.ErrBusy) || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "try again") {
		t.Errorf("Update = %v", err)
	}
}

// SavePending takes the lock too: it waits for an update under way.
func TestSavePendingWaitsForTheLock(t *testing.T) {
	path := useTempPath(t)
	if err := Save(Config{}); err != nil {
		t.Fatal(err)
	}
	restore := lockWait
	lockWait = 200 * time.Millisecond
	t.Cleanup(func() { lockWait = restore })
	held, err := fsx.LockForeign(path+".lock", 0)
	if err != nil {
		t.Fatal(err)
	}
	c := Config{PendingLink: &PendingLink{Code: "c", ClaimSecret: "s"}}
	if err := SavePending(&c); !errors.Is(err, fsx.ErrBusy) {
		t.Errorf("SavePending with the lock held = %v", err)
	}
	if err := SaveToken(&Config{}, "tok"); !errors.Is(err, fsx.ErrBusy) {
		t.Errorf("SaveToken with the lock held = %v", err)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := SavePending(&c); err != nil {
		t.Fatal(err)
	}
	if got := mustLoad(t); got.PendingLink == nil || got.PendingLink.Code != "c" {
		t.Errorf("pending link %+v", got.PendingLink)
	}
}

// A --config file in a folder that does not exist yet can be updated: the
// folder is made, as Save makes it.
func TestUpdateMakesTheFolderOfANewConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "etc", "layerdeck", "x.json")
	t.Cleanup(SetPath(path))
	if err := Update(func(c *Config) (bool, error) {
		c.Server = "https://a.example"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := mustLoad(t); c.Server != "https://a.example" {
		t.Errorf("server %q", c.Server)
	}
}

// foreignFolder makes the owner check of a --config file's folder fail,
// as it does for a folder another user owns that this one may write
// (/etc/layerdeck with a group, say).
func foreignFolder(t *testing.T) {
	t.Helper()
	old := lockForeign
	lockForeign = func(path string, _ time.Duration) (*fsx.Lock, error) {
		return nil, &fsx.UnsafeDirError{Dir: filepath.Dir(path), Reason: "belongs to another user (uid 0)"}
	}
	t.Cleanup(func() { lockForeign = old })
}

// A config this user can write is saveable in a folder it does not own:
// the lock is then taken in this user's state folder, one per config, and
// still keeps two changes apart.
func TestAConfigInAnotherUsersFolderIsLockedInTheStateFolder(t *testing.T) {
	path := useTempPath(t)
	foreignFolder(t)
	if err := Update(func(c *Config) (bool, error) {
		c.Server = "https://a.example"
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := mustLoad(t); c.Server != "https://a.example" {
		t.Errorf("server %q", c.Server)
	}
	if err := SaveToken(&Config{}, "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".lock"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a lock beside the config: %v", err)
	}
	restore := lockWait
	lockWait = 200 * time.Millisecond
	t.Cleanup(func() { lockWait = restore })
	held, err := fsx.TryLock(state.ConfigLockPath(path), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Unlock() })
	if err := Update(func(*Config) (bool, error) { return true, nil }); !errors.Is(err, fsx.ErrBusy) {
		t.Errorf("Update with the state folder's lock held = %v", err)
	}
	if other := filepath.Join(filepath.Dir(path), "other.json"); state.ConfigLockPath(other) == state.ConfigLockPath(path) {
		t.Error("two configs share one lock")
	}
}
