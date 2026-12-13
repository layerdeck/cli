package main

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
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

func TestTheLauncherRunsTheDaemonBesideItAndExitsWithItsCode(t *testing.T) {
	self := launcherBeside(t)
	out := filepath.Join(t.TempDir(), "got")
	for _, code := range []int{0, 3} {
		environ := append(os.Environ(), "BG_OUT="+out, "BG_EXIT="+strconv.Itoa(code), "LAYERDECK_SERVICE=")
		args := []string{"-test.run=^TestHelperDaemon$", "--", "run", "--config", `C:\Users\Me Co\config.v2.json`}
		if got := launch(self, args, environ); got != code {
			t.Errorf("exit %d, want %d", got, code)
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
	if got := launch(self, []string{"run"}, os.Environ()); got != 1 {
		t.Errorf("exit %d, want 1", got)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	daemon := filepath.Join(filepath.Dir(self), daemonName())
	if !strings.Contains(string(raw), "ERROR layerdeck-bg: could not start "+daemon) || !strings.Contains(string(raw), "the scheduled task tries again in a minute") {
		t.Errorf("log %q", raw)
	}
}

func TestTheLogIsBesideTheLauncherByDefault(t *testing.T) {
	t.Setenv("LAYERDECK_LOG", "")
	self := filepath.Join(t.TempDir(), "layerdeck-bg.exe")
	if got := logPath(self); got != filepath.Join(filepath.Dir(self), "layerdeck_print.log") {
		t.Errorf("log %s", got)
	}
}
