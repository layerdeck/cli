package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/problem"
)

// lockedBuffer is a stderr the daemon's goroutines write while the test
// reads it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// daemonUp runs layerdeck run in this process until stop or the test's
// end, and waits until it answers on the control socket.
func daemonUp(t *testing.T) (stop func() int, stderr *lockedBuffer) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stderr = &lockedBuffer{}
	done := make(chan int, 1)
	go func() { done <- runDaemon(ctx, nil, stderr) }()
	var once sync.Once
	code := 0
	stop = func() int {
		once.Do(func() {
			cancel()
			code = <-done
		})
		return code
	}
	t.Cleanup(func() { stop() })
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := control.GetStatus(context.Background(), netx.Dial(), control.Path(), time.Second); err == nil {
			return stop, stderr
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon did not answer within 5 s; stderr %q", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func statusJSON(t *testing.T) (control.Status, int) {
	t.Helper()
	var out bytes.Buffer
	code := run([]string{"status", "--json"}, &out, io.Discard)
	var st control.Status
	if err := json.Unmarshal(out.Bytes(), &st); err != nil {
		t.Fatalf("status --json: %v\n%s", err, out.String())
	}
	return st, code
}

func hasProblem(st control.Status, id string) bool {
	for _, p := range st.Problems {
		if p.ID == id {
			return true
		}
	}
	return false
}

// A config with no token: the daemon contacts nothing.
func notLinked(t *testing.T) {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(config.Config{Server: "http://127.0.0.1:9"}); err != nil {
		t.Fatal(err)
	}
}

func TestRunServesStatusAndStopsCleanly(t *testing.T) {
	notLinked(t)
	stop, stderr := daemonUp(t)
	st, code := statusJSON(t)
	if code != 1 || st.Daemon != control.Running || st.Token != control.NotSet || !hasProblem(st, problem.NotLinked) {
		t.Errorf("exit %d, status %+v", code, st)
	}
	var second bytes.Buffer
	if code := runDaemon(context.Background(), nil, &second); code != 1 || !strings.Contains(second.String(), "already serves") {
		t.Errorf("a second daemon: exit %d, %q", code, second.String())
	}
	if code := stop(); code != 0 {
		t.Errorf("exit %d after a stop; stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "daemon running (run ") {
		t.Errorf("stderr %q", stderr.String())
	}
	st, _ = statusJSON(t)
	if st.Daemon != control.NotRunning || !hasProblem(st, problem.DaemonNotRunning) {
		t.Errorf("after the stop: %+v", st)
	}
}

func TestRunTakesNoArguments(t *testing.T) {
	var errOut bytes.Buffer
	if code := run([]string{"run", "--now"}, io.Discard, &errOut); code != 2 || !strings.Contains(errOut.String(), "unknown argument") {
		t.Errorf("exit %d, %q", code, errOut.String())
	}
}

func TestDoctorOfflineOnAComputerNotLinked(t *testing.T) {
	notLinked(t)
	var out bytes.Buffer
	code := run([]string{"doctor", "--offline"}, &out, io.Discard)
	if code != 1 || !strings.Contains(out.String(), "fail  link") || !strings.Contains(out.String(), hint.Command("link")) {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}

func TestStatusTextWithNoDaemon(t *testing.T) {
	notLinked(t)
	var out bytes.Buffer
	if code := run([]string{"status"}, &out, io.Discard); code != 1 || !strings.Contains(out.String(), "Daemon    not running") {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}

// status and doctor change nothing: with only Python's config and outbox
// on this computer, neither copies Python's items into a new outbox (that
// is the hook's and the daemon's job), nor makes the state folder.
func TestStatusAndDoctorLeavePythonsOutboxAlone(t *testing.T) {
	isolate(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), "config", config.FileName)))
	pyDir := t.TempDir()
	py := filepath.Join(pyDir, "config.json")
	if err := os.WriteFile(py, []byte(`{"server":"http://127.0.0.1:9"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYERDECK_CONFIG", py)
	item := `{"format": "layerdeck-outbox", "kind": "print", "key": "k", "group": "", "label": "k", "method": "POST", ` +
		`"path": "/v1/prints", "server": "http://127.0.0.1:9", "created_at": "2026-12-01T10:00:00Z", "attempts": 0, ` +
		`"last_error": "", "body": {}}`
	if err := os.MkdirAll(filepath.Join(pyDir, "outbox"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pyDir, "outbox", "1764583200000000001-print-k.json"), []byte(item), 0o600); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(t.TempDir(), "base")
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("HOME", base)
	t.Setenv("LOCALAPPDATA", base)

	for _, args := range [][]string{{"status"}, {"status", "--json"}, {"doctor", "--offline"}} {
		run(args, io.Discard, io.Discard)
		if _, err := os.Stat(base); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%q made the state folder %s (%v)", args, base, err)
		}
	}
}

// A start failure whose sentence names its fix is shown as it is; a raw
// one gets a real fix; a daemon that ran and then lost its socket is told
// to start again. None says "start it again" twice or over another fix.
func TestRunFailureMessages(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	sock := filepath.Join(t.TempDir(), "layerdeck", "control.sock")
	fixed := &control.FixedError{Err: errors.New(sock + " exists and is not a socket, so Layerdeck will not remove it; move it away and try again")}
	if got := runFailure(fixed, sock, false); got != fixed.Error() {
		t.Errorf("a fixed error: %q", got)
	}
	unsafe := &fsx.UnsafeDirError{Dir: filepath.Dir(sock), Reason: "is a symbolic link"}
	if got := runFailure(fmt.Errorf("wrapped: %w", unsafe), sock, false); got != "wrapped: "+unsafe.Error() {
		t.Errorf("an unsafe folder: %q", got)
	}
	raw := errors.New("mkdir: not a directory")
	got := runFailure(raw, sock, false)
	if !strings.Contains(got, "mkdir: not a directory") || !strings.Contains(got, "/opt/ld/layerdeck run") ||
		strings.Count(got, "start it again") != 1 {
		t.Errorf("a raw error: %q", got)
	}
	if runtime.GOOS != "windows" && !strings.Contains(got, filepath.Dir(sock)) {
		t.Errorf("a raw error does not name the folder: %q", got)
	}
	lost := errors.New("the control socket " + sock + " stopped serving (EOF)")
	if got := runFailure(lost, sock, true); !strings.HasSuffix(got, "; start it again with: /opt/ld/layerdeck run") {
		t.Errorf("a lost socket: %q", got)
	}
}

// A daemon that cannot start says why once, with the fix Listen gave, and
// the log does not claim that a daemon stopped.
func TestRunThatCannotStartShowsListensFix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a pipe's name cannot be taken by a file")
	}
	_, log := isolate(t)
	notLinked(t)
	// A short folder (MkdirTemp makes it 0700): under t.TempDir() on macOS
	// the socket path is longer than a Unix socket allows, and Listen
	// refuses it before it looks at the file.
	runDir, err := os.MkdirTemp("/tmp", "ld")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	t.Setenv("XDG_RUNTIME_DIR", runDir)
	if err := os.MkdirAll(filepath.Join(runDir, "layerdeck"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(control.Path(), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var errOut bytes.Buffer
	if code := runDaemon(context.Background(), nil, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if got := errOut.String(); !strings.Contains(got, "move it away and try again") || strings.Contains(got, "start it again") {
		t.Errorf("stderr %q", got)
	}
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), "the daemon stopped") || !strings.Contains(string(logged), "did not start") {
		t.Errorf("log %q", logged)
	}
}
