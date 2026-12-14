package main

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/service/servicetest"
)

// fakeServices makes the service command use goos's manager with a fake
// runner, and this test's home and program.
func fakeServices(t *testing.T, goos string) *servicetest.Fake {
	t.Helper()
	fake := servicetest.New()
	oldGOOS, oldRunner, oldRoot, oldUID := serviceGOOS, serviceRunner, serviceRoot, serviceUID
	serviceGOOS, serviceRunner, serviceRoot = goos, fake, t.TempDir()
	serviceUID = func() int { return 501 }
	t.Cleanup(func() { serviceGOOS, serviceRunner, serviceRoot, serviceUID = oldGOOS, oldRunner, oldRoot, oldUID })
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))
	t.Setenv("USER", "me")
	t.Cleanup(hint.SetProgram(filepath.Join(home, "bin", "layerdeck")))
	return fake
}

func TestServiceInstallWritesAUnitForThisConfigAndWarnsWhenNotLinked(t *testing.T) {
	cfg, _ := isolate(t)
	fake := fakeServices(t, "linux")
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", cfg, "service", "install"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	home, _ := os.UserHomeDir()
	unit, err := os.ReadFile(filepath.Join(home, ".config", "systemd", "user", "layerdeck.service"))
	if err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs(cfg)
	// The unit quotes a path systemd would split or unescape, such as a
	// Windows one with its backslashes.
	if !strings.Contains(string(unit), "run --config "+service.SystemdArg(abs)) {
		t.Errorf("unit:\n%s", unit)
	}
	if !strings.Contains(errOut.String(), "warning: this computer is not linked") || !strings.Contains(errOut.String(), "installed anyway") {
		t.Errorf("stderr %q", errOut.String())
	}
	if !strings.Contains(out.String(), "started layerdeck.service") || !strings.Contains(out.String(), "see what it does with: ") {
		t.Errorf("stdout %q", out.String())
	}
	if !strings.Contains(strings.Join(fake.Calls(), "\n"), "systemctl --user restart layerdeck.service") {
		t.Errorf("calls %q", fake.Calls())
	}
}

func TestServiceInstallOfALinkedComputerHasNoWarning(t *testing.T) {
	cfg, _ := isolate(t)
	fakeServices(t, "linux")
	defer config.SetPath(cfg)()
	if err := config.Save(config.Config{Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", cfg, "service", "install", "--no-start"}, &out, &errOut); code != 0 || errOut.String() != "" {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if strings.Contains(out.String(), "see what it does") {
		t.Errorf("stdout %q", out.String())
	}
}

func TestServiceUninstallAndRestart(t *testing.T) {
	isolate(t)
	fakeServices(t, "darwin")
	var out, errOut bytes.Buffer
	if code := run([]string{"service", "restart"}, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "no Layerdeck service is installed. Install it with: "+hint.Command("service", "install")) {
		t.Errorf("restart with none: exit %d, stderr %q", code, errOut.String())
	}
	for _, args := range [][]string{{"service", "install"}, {"service", "restart"}, {"service", "uninstall"}} {
		out.Reset()
		errOut.Reset()
		if code := run(args, &out, &errOut); code != 0 {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
	if !strings.Contains(out.String(), "removed ") {
		t.Errorf("stdout %q", out.String())
	}
}

func TestServiceUsageErrors(t *testing.T) {
	isolate(t)
	fake := fakeServices(t, "linux")
	for _, args := range [][]string{{"service"}, {"service", "start"}, {"service", "install", "--now"}, {"service", "restart", "--linger"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage: layerdeck service install") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"service", "--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "--no-start") {
		t.Errorf("help: exit %d, stdout %q", code, out.String())
	}
	serviceGOOS = "plan9"
	errOut.Reset()
	if code := run([]string{"service", "install"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "no background service on plan9") {
		t.Errorf("plan9: exit %d, stderr %q", code, errOut.String())
	}
	if len(fake.Calls()) != 0 {
		t.Errorf("calls %q", fake.Calls())
	}
}

func TestAskYesNoTakesTheDefaultOnAnEmptyAnswer(t *testing.T) {
	for in, want := range map[string]bool{"\n": true, "y\n": true, "YES\n": true, "n\n": false, "nope\n": false, "": false} {
		var out bytes.Buffer
		if got := askYesNo(bufio.NewReader(strings.NewReader(in)), &out)("Keep it?", true); got != want {
			t.Errorf("%q: %v, want %v", in, got, want)
		}
		if out.String() != "Keep it? [Y/n] " {
			t.Errorf("prompt %q", out.String())
		}
	}
}

func TestStatusAndDoctorShowTheService(t *testing.T) {
	cfg, _ := isolate(t)
	fake := fakeServices(t, "linux")
	var out, errOut bytes.Buffer
	if code := run([]string{"--config", cfg, "status", "--json"}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"service": {`) || !strings.Contains(out.String(), `"manager": "systemd"`) ||
		!strings.Contains(out.String(), `"id": "service_missing"`) {
		t.Errorf("status:\n%s", out.String())
	}
	if !strings.Contains(strings.Join(fake.Calls(), "\n"), "systemctl --user is-active layerdeck.service") {
		t.Errorf("calls %q", fake.Calls())
	}
	out.Reset()
	if code := run([]string{"--config", cfg, "doctor", "--offline"}, &out, &errOut); code != 1 {
		t.Fatalf("doctor exit %d", code)
	}
	if !strings.Contains(out.String(), "service   not installed") || !strings.Contains(out.String(), "config.v2.json service install\n") {
		t.Errorf("doctor:\n%s", out.String())
	}
}
