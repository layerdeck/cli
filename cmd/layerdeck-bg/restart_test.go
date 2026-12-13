package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	launchinfo "github.com/layerdeck/cli/internal/launch"
)

// A daemon that updated its binary exits with launchinfo.RestartExitCode: the
// launcher starts the new one at once, waits for nothing and logs nothing.
func TestSuperviseStartsAnUpdatedDaemonAgainAtOnce(t *testing.T) {
	codes := []int{launchinfo.RestartExitCode, 0}
	starts := 0
	start := func() (int, error) {
		code := codes[starts]
		starts++
		return code, nil
	}
	waited, logged := 0, 0
	got, _ := supervise(context.Background(), start,
		func(context.Context, time.Duration) { waited++ },
		func(string, ...any) { logged++ }, func() bool { return false })
	if got != 0 || starts != 2 || waited != 0 || logged != 0 {
		t.Errorf("exit %d after %d starts, %d waits, %d log lines; want 0 after 2, none", got, starts, waited, logged)
	}
}

// An update that replaced the launcher too: at the daemon's exit 75 the
// launcher hands over to the new one instead of starting the daemon.
func TestSuperviseHandsOverWhenTheLauncherWasReplaced(t *testing.T) {
	starts := 0
	code, handover := supervise(context.Background(),
		func() (int, error) { starts++; return launchinfo.RestartExitCode, nil },
		func(context.Context, time.Duration) { t.Error("waited") },
		func(string, ...any) { t.Error("logged") }, func() bool { return true })
	if !handover || code != launchinfo.RestartExitCode || starts != 1 {
		t.Errorf("code %d, handover %v after %d starts", code, handover, starts)
	}
}

// The task's launcher runs the new one and stays, starting the newest
// again each time a nested one is replaced; a nested launcher only asks
// the one above it to.
func TestHandOverKeepsOneNewLauncherRunning(t *testing.T) {
	codes := []int{relaunchExitCode, relaunchExitCode, 0}
	runs := 0
	got := handOver(false, func() (int, error) { c := codes[runs]; runs++; return c, nil },
		func(string, ...any) { t.Error("logged") })
	if got != 0 || runs != 3 {
		t.Errorf("exit %d after %d runs", got, runs)
	}
	if got := handOver(true, func() (int, error) { t.Error("a nested launcher started one"); return 0, nil }, nil); got != relaunchExitCode {
		t.Errorf("nested: exit %d", got)
	}
	var logged string
	if got := handOver(false, func() (int, error) { return 0, errors.New("gone") },
		func(f string, a ...any) { logged = fmt.Sprintf(f, a...) }); got != 1 || !strings.Contains(logged, "could not start the updated launcher (gone)") {
		t.Errorf("exit %d, logged %q", got, logged)
	}
}

// The launcher sees its file replaced when an update renamed it aside and
// moved another in, not when it is only touched.
func TestTheLauncherSeesItsFileReplaced(t *testing.T) {
	self := filepath.Join(t.TempDir(), "layerdeck-bg.exe")
	if err := os.WriteFile(self, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	was, err := os.Stat(self)
	if err != nil {
		t.Fatal(err)
	}
	if fileChanged(self, was) || fileChanged(self, nil) {
		t.Error("changed before the update")
	}
	if err := os.Rename(self, self+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(self, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !fileChanged(self, was) {
		t.Error("not changed after the update")
	}
}

// A nested launcher runs itself with the mark, and the daemon never gets it.
func TestTheNestedMarkStaysWithTheLauncher(t *testing.T) {
	environ := []string{"A=1", nestedEnv + "=1"}
	if got := launcherCommand("/x/layerdeck-bg.exe", nil, environ[:1]).Env; !slices.Contains(got, nestedEnv+"=1") {
		t.Errorf("launcher env %q", got)
	}
	if got := command("/x/layerdeck-bg.exe", nil, environ).Env; slices.Contains(got, nestedEnv+"=1") || !slices.Contains(got, "A=1") {
		t.Errorf("daemon env %q", got)
	}
}
