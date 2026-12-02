package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/testenv"
)

func TestTheStateFolderPerOS(t *testing.T) {
	var want string
	switch runtime.GOOS {
	case "windows":
		want = filepath.Join(os.Getenv("LOCALAPPDATA"), "Layerdeck", "state")
	case "darwin":
		home, _ := os.UserHomeDir()
		want = filepath.Join(home, "Library", "Application Support", "Layerdeck")
	default:
		want = filepath.Join(os.Getenv("XDG_STATE_HOME"), "layerdeck")
		t.Setenv("XDG_STATE_HOME", "")
		home, _ := os.UserHomeDir()
		if got := Dir(); got != filepath.Join(home, ".local", "state", "layerdeck") {
			t.Errorf("without XDG_STATE_HOME: %q", got)
		}
		t.Setenv("XDG_STATE_HOME", filepath.Join(testenv.Root(), "home", ".local", "state"))
	}
	if Dir() != want || OutboxDir() != filepath.Join(want, "outbox") {
		t.Errorf("Dir() = %q, OutboxDir() = %q; want %q", Dir(), OutboxDir(), want)
	}
}

const oldServer = "https://old.example"

func ownedBy(server string) func(string) bool {
	return func(s string) bool { return s == server }
}

func item(server string) string {
	return `{"format":"layerdeck-outbox","kind":"print","server":"` + server + `"}`
}

// writeFiles writes each file (a path relative to the state folder) with
// its text, and returns the state folder.
func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir, err := Ensure()
	if err != nil {
		t.Fatal(err)
	}
	for rel, text := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func pendingFile(t *testing.T, config, server string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]string{"config": config, "server": server, "code": "A", "claim_secret": "s"})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// freshState gives the test a state folder of its own, on every OS: the
// package's tests share one temp home otherwise. It returns the base
// folder, for a helper process (whose testenv.Main points it elsewhere).
func freshState(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	useState(t, base)
	return base
}

func useState(t *testing.T, base string) {
	t.Helper()
	for _, key := range []string{"XDG_STATE_HOME", "LOCALAPPDATA", "HOME", "USERPROFILE"} {
		t.Setenv(key, base)
	}
}

func clearOld(t *testing.T, o ClearOptions) int {
	t.Helper()
	lock, err := LockQueue(0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock() }()
	dropped, err := Clear(lock, o)
	if err != nil {
		t.Fatal(err)
	}
	return dropped
}

// The config and the state folders may be one folder (XDG_CONFIG_HOME and
// XDG_STATE_HOME set alike): Clear removes the old server's records and
// nothing else, so the Go config, Python's config, migration receipts,
// other servers' items, an unreadable item and live locks all stay.
func TestClearRemovesOnlyTheOldServersRecords(t *testing.T) {
	freshState(t)
	configA := filepath.Join(Dir(), "config.v2.json")
	configB := filepath.Join(t.TempDir(), "other.json")
	dir := writeFiles(t, map[string]string{
		"config.v2.json":                 `{"version":2,"server":"https://new.example"}`,
		"config.json":                    `{"token":"python"}`,
		"history.json":                   "{}",
		SocketName:                       "",
		"outbox/1-print-a.json":          item(oldServer),
		"outbox/2-print-b.json":          item("https://new.example"),
		"outbox/3-print-c.json":          "{not json",
		"outbox/4-print-d.json":          `{"server":"` + oldServer + `"}`, // not an outbox item
		"outbox/rejected/0-print-e.json": item(oldServer),
		"outbox/.lock":                   "",
		"outbox/.python-imported":        "",
		"outbox/.python-import-progress": "{}",
	})
	if err := os.WriteFile(PendingPath(configA), pendingFile(t, configA, oldServer), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(PendingPath(configB), pendingFile(t, configB, oldServer), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err := fsx.TryLock(filepath.Join(dir, "outbox", ".lock"), 0) // a flush in another process
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Unlock() }()

	if dropped := clearOld(t, ClearOptions{Owns: ownedBy(oldServer), Config: configA}); dropped != 2 {
		t.Errorf("dropped %d, want the old server's 2 items", dropped)
	}
	for _, gone := range []string{"outbox/1-print-a.json", "outbox/rejected/0-print-e.json"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(gone))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s stayed: %v", gone, err)
		}
	}
	if _, err := os.Stat(PendingPath(configA)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("this config's pending link for the old server stayed: %v", err)
	}
	for _, kept := range []string{"config.v2.json", "config.json", "history.json", SocketName, "outbox/2-print-b.json",
		"outbox/3-print-c.json", "outbox/4-print-d.json", "outbox/.lock", "outbox/" + QueueLockName,
		"outbox/.python-imported", "outbox/.python-import-progress"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(kept))); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
	if _, err := os.Stat(PendingPath(configB)); err != nil {
		t.Errorf("another config's pending link was removed: %v", err)
	}
}

// Python's outbox is next to Python's config: when the two roots coincide,
// it is this outbox too, and its items are Python's to send.
func TestClearKeepsPythonsQueueWhenItIsThisOutbox(t *testing.T) {
	freshState(t)
	dir := writeFiles(t, map[string]string{"outbox/1-print-a.json": item(oldServer)})
	if dropped := clearOld(t, ClearOptions{Owns: ownedBy(oldServer), Keep: []string{filepath.Join(dir, "outbox")}}); dropped != 0 {
		t.Errorf("dropped %d from Python's queue", dropped)
	}
	if _, err := os.Stat(filepath.Join(dir, "outbox", "1-print-a.json")); err != nil {
		t.Errorf("Python's item was removed: %v", err)
	}
}

func TestClearNeedsTheQueueLock(t *testing.T) {
	freshState(t)
	writeFiles(t, map[string]string{"outbox/1-print-a.json": item(oldServer)})
	if _, err := Clear(nil, ClearOptions{Owns: ownedBy(oldServer)}); err == nil {
		t.Fatal("Clear without the queue lock did not fail")
	}
	if len(mustList(t, OutboxDir())) != 1 {
		t.Error("an item was removed without the lock")
	}
}

func mustList(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestClearWithNoFolderDropsNothing(t *testing.T) {
	if err := os.RemoveAll(Dir()); err != nil {
		t.Fatal(err)
	}
	if dropped := clearOld(t, ClearOptions{Owns: ownedBy(oldServer)}); dropped != 0 {
		t.Errorf("Clear = %d", dropped)
	}
}

func TestEachConfigHasItsOwnPendingLinkFile(t *testing.T) {
	a, b := filepath.Join(t.TempDir(), "a.json"), filepath.Join(t.TempDir(), "b.json")
	if PendingPath(a) == PendingPath(b) || filepath.Dir(PendingPath(a)) != Dir() {
		t.Errorf("PendingPath(a) = %s, PendingPath(b) = %s", PendingPath(a), PendingPath(b))
	}
	if PendingPath(a) != PendingPath(filepath.Join(filepath.Dir(a), ".", "a.json")) {
		t.Error("one config, two names: the path is not made absolute and clean first")
	}
}

// TestHelperQueueWriter is not a test: TestAWriterAndAServerSwitchTakeTurns
// runs this binary again with LD_QUEUE_WRITER set to a server and
// LD_QUEUE_STATE to the test's state base. It takes the queue lock, says
// "locked", saves an item for that server, and lets go when stdin closes.
func TestHelperQueueWriter(t *testing.T) {
	server := os.Getenv("LD_QUEUE_WRITER")
	if server == "" {
		t.Skip("helper process only")
	}
	useState(t, os.Getenv("LD_QUEUE_STATE"))
	lock, err := LockQueue(10 * time.Second)
	if err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	fmt.Println("locked")
	if err := os.WriteFile(filepath.Join(OutboxDir(), "9-print-w.json"), []byte(item(server)), 0o600); err != nil {
		fmt.Println("error", err)
		os.Exit(1)
	}
	_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	if err := lock.Unlock(); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

func startWriter(t *testing.T, base, server string) (lines <-chan string, release func()) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperQueueWriter$")
	cmd.Env = append(os.Environ(), "LD_QUEUE_WRITER="+server, "LD_QUEUE_STATE="+base)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	out := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		out <- line
	}()
	return out, func() {
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Errorf("writer: %v", err)
		}
	}
}

// Two processes cross a server switch. A writer that saves first, still
// with the old server, has its item cleared with the old server's; a
// writer that comes while the switch holds the lock waits, and its item
// for the new server survives.
func TestAWriterAndAServerSwitchTakeTurns(t *testing.T) {
	base := freshState(t)
	if _, err := Ensure(); err != nil {
		t.Fatal(err)
	}
	t.Run("the writer first", func(t *testing.T) {
		lines, release := startWriter(t, base, oldServer)
		if line := <-lines; line != "locked\n" {
			t.Fatalf("writer said %q", line)
		}
		if _, err := LockQueue(100 * time.Millisecond); !errors.Is(err, fsx.ErrBusy) {
			t.Fatalf("the switch did not wait for the writer: %v", err)
		}
		release()
		if dropped := clearOld(t, ClearOptions{Owns: ownedBy(oldServer)}); dropped != 1 {
			t.Errorf("dropped %d, want the writer's old-server item", dropped)
		}
	})
	t.Run("the switch first", func(t *testing.T) {
		lock, err := LockQueue(0)
		if err != nil {
			t.Fatal(err)
		}
		lines, release := startWriter(t, base, "https://new.example")
		select {
		case line := <-lines:
			t.Fatalf("the writer did not wait for the switch: %q", line)
		case <-time.After(300 * time.Millisecond):
		}
		if _, err := Clear(lock, ClearOptions{Owns: ownedBy(oldServer)}); err != nil {
			t.Fatal(err)
		}
		if err := lock.Unlock(); err != nil {
			t.Fatal(err)
		}
		if line := <-lines; line != "locked\n" {
			t.Fatalf("writer said %q", line)
		}
		release()
		if got := mustList(t, OutboxDir()); len(got) != 1 || got[0] != "9-print-w.json" {
			t.Errorf("outbox %v, want the new server's item", got)
		}
	})
}
