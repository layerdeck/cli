package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/hint"
)

// serviceEnv is LAYERDECK_SERVICE as this process started with it:
// testenv.Main unsets it before any test runs.
var serviceEnv = os.Getenv("LAYERDECK_SERVICE")

// TestHelperDaemon is not a test: launch runs a copy of this test binary
// as the daemon. It exits with the code its arguments name, after
// writing what it got to $BG_OUT.
func TestHelperDaemon(t *testing.T) {
	out := os.Getenv("BG_OUT")
	if out == "" {
		t.Skip("helper process only")
	}
	args := os.Args[1:]
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[i+1:]
	}
	text := strings.Join(args, "|") + "\nLAYERDECK_SERVICE=" + serviceEnv + "\n"
	if err := os.WriteFile(out, []byte(text), 0o600); err != nil {
		os.Exit(99)
	}
	code, _ := strconv.Atoi(os.Getenv("BG_EXIT"))
	os.Exit(code)
}

// launcherBeside puts a copy of this test binary where the launcher
// expects the daemon, and returns the launcher's own path in that folder.
func launcherBeside(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "my apps")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, daemonName()), raw, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "layerdeck-bg"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(dir, name)
}

// stopAtFirstWait is a wait that ends the launcher's context, so launch
// returns at the first restart; it counts the waits.
func stopAtFirstWait(cancel context.CancelFunc, waits *[]time.Duration) func(context.Context, time.Duration) {
	return func(_ context.Context, d time.Duration) {
		*waits = append(*waits, d)
		cancel()
	}
}

func TestTheLauncherRunsTheDaemonBesideIt(t *testing.T) {
	self := launcherBeside(t)
	out := filepath.Join(t.TempDir(), "got")
	t.Setenv("LAYERDECK_LOG", filepath.Join(t.TempDir(), "layerdeck_print.log"))
	for _, code := range []int{0, 3} {
		ctx, cancel := context.WithCancel(context.Background())
		var waits []time.Duration
		environ := append(os.Environ(), "BG_OUT="+out, "BG_EXIT="+strconv.Itoa(code), "LAYERDECK_SERVICE=")
		args := []string{"-test.run=^TestHelperDaemon$", "--", "run", "--config", `C:\Users\Me Co\config.v2.json`}
		if got := launch(ctx, self, args, environ, stopAtFirstWait(cancel, &waits)); got != code {
			t.Errorf("exit %d, want %d", got, code)
		}
		cancel()
		// A clean exit ends the launcher; a crash is waited on to start
		// again.
		if wantWaits := min(code, 1); len(waits) != wantWaits {
			t.Errorf("exit %d: %d waits, want %d", code, len(waits), wantWaits)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		want := `run|--config|C:\Users\Me Co\config.v2.json` + "\nLAYERDECK_SERVICE=1\n"
		if string(raw) != want {
			t.Errorf("the daemon got %q, want %q", raw, want)
		}
	}
}

func TestAFailureToStartTheDaemonGoesToTheLog(t *testing.T) {
	self := filepath.Join(t.TempDir(), "empty", "layerdeck-bg.exe")
	log := filepath.Join(t.TempDir(), "layerdeck_print.log")
	t.Setenv("LAYERDECK_LOG", log)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	if got := launch(ctx, self, []string{"run", "--config", "/c.json"}, os.Environ(), stopAtFirstWait(cancel, &waits)); got != 1 {
		t.Errorf("exit %d, want 1", got)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	daemon := filepath.Join(filepath.Dir(self), daemonName())
	reinstall := hint.JoinPOSIX([]string{daemon, "--config", "/c.json", "service", "install"})
	if runtime.GOOS == "windows" {
		reinstall = hint.JoinWindows([]string{daemon, "--config", "/c.json", "service", "install"})
	}
	for _, want := range []string{"ERROR layerdeck-bg: " + daemon + ": could not start it", "it starts again in a minute",
		"install the service again with: " + reinstall} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("log lacks %q:\n%s", want, raw)
		}
	}
	if !reflect.DeepEqual(waits, []time.Duration{time.Minute}) {
		t.Errorf("waits %v", waits)
	}
}

func TestSuperviseStartsTheDaemonAgainAfterEachFailureUntilACleanExit(t *testing.T) {
	results := []struct {
		code int
		err  error
	}{{2, nil}, {2, nil}, {0, errors.New("could not start it: gone")}, {7, nil}, {0, nil}}
	starts := 0
	start := func() (int, error) {
		r := results[starts]
		starts++
		return r.code, r.err
	}
	var waits []time.Duration
	var logged []string
	got, _ := supervise(context.Background(), start,
		func(_ context.Context, d time.Duration) { waits = append(waits, d) },
		func(format string, a ...any) { logged = append(logged, fmt.Sprintf(format, a...)) }, func() bool { return false })
	if got != 0 || starts != 5 {
		t.Errorf("exit %d after %d starts, want 0 after 5", got, starts)
	}
	if !reflect.DeepEqual(waits, []time.Duration{time.Minute, time.Minute, time.Minute, time.Minute}) {
		t.Errorf("waits %v", waits)
	}
	// The same failure twice in a row is logged once.
	want := []string{
		"exited with code 2; it starts again in a minute, and again after each failure, while the scheduled task runs",
		"could not start it: gone; it starts again in a minute, and again after each failure, while the scheduled task runs",
		"exited with code 7; it starts again in a minute, and again after each failure, while the scheduled task runs",
	}
	if !reflect.DeepEqual(logged, want) {
		t.Errorf("logged:\n%s", strings.Join(logged, "\n"))
	}
}

func TestSuperviseEndsWithTheLastCodeWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	got, _ := supervise(ctx, func() (int, error) { return 4, nil },
		func(context.Context, time.Duration) { cancel() }, func(string, ...any) {}, func() bool { return false })
	if got != 4 {
		t.Errorf("exit %d, want 4", got)
	}
}

func TestSleepEndsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { sleep(ctx, time.Hour); close(done) }()
	<-done
}

func TestTheLogIsBesideTheLauncherByDefault(t *testing.T) {
	t.Setenv("LAYERDECK_LOG", "")
	self := filepath.Join(t.TempDir(), "layerdeck-bg.exe")
	if got := logPath(self); got != filepath.Join(filepath.Dir(self), "layerdeck_print.log") {
		t.Errorf("log %s", got)
	}
}
