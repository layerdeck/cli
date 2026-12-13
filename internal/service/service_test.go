package service_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/service/servicetest"
)

func TestTheRealRunnerRefusesToRunInATest(t *testing.T) {
	if _, err := (service.Exec{}).Run(context.Background(), "systemctl", "--user", "show-environment"); !errors.Is(err, service.ErrInTest) {
		t.Fatalf("Exec ran a command in a test: %v", err)
	}
	if (service.Exec{}).Has("sh") {
		t.Error("Exec found a tool in a test, so a manager would go on to run it")
	}
}

func TestTheFakeAnswersInTurnAndRecordsEveryCall(t *testing.T) {
	f := servicetest.New().On("launchctl bootstrap gui/1 x", servicetest.Result{Code: 5, Stderr: "Bootstrap failed: 5"}, servicetest.Result{}).Missing("loginctl")
	ctx := context.Background()
	_, err := f.Run(ctx, "launchctl", "bootstrap", "gui/1", "x")
	var exit *service.ExitError
	if !errors.As(err, &exit) || exit.Code != 5 || exit.Error() != "`launchctl bootstrap gui/1 x` exited 5 (Bootstrap failed: 5)" {
		t.Fatalf("first answer: %v", err)
	}
	if _, err := f.Run(ctx, "launchctl", "bootstrap", "gui/1", "x"); err != nil {
		t.Fatalf("second answer: %v", err)
	}
	if _, err := f.Run(ctx, "loginctl", "show-user", "me"); !errors.Is(err, exec.ErrNotFound) || f.Has("loginctl") || !f.Has("systemctl") {
		t.Fatalf("a missing tool: %v", err)
	}
	want := []string{"launchctl bootstrap gui/1 x", "launchctl bootstrap gui/1 x", "loginctl show-user me"}
	if got := f.Calls(); !reflect.DeepEqual(got, want) {
		t.Errorf("calls %q, want %q", got, want)
	}
}

func TestExecStartArgvFromSystemctlShowAndFromTheFile(t *testing.T) {
	for _, c := range []struct {
		text string
		want []string
	}{
		{"{ path=/nix/store/abc-layerdeck/bin/layerdeck ; argv[]=/nix/store/abc-layerdeck/bin/layerdeck run --config /home/me/.config/layerdeck/config.v2.json ; ignore_errors=no ; start_time=[n/a] }",
			[]string{"/nix/store/abc-layerdeck/bin/layerdeck", "run", "--config", "/home/me/.config/layerdeck/config.v2.json"}},
		// argv[] is joined with no quotes: the program comes whole from
		// path=, the rest is split on spaces.
		{"{ path=/home/me/my apps/layerdeck ; argv[]=/home/me/my apps/layerdeck run --config /home/me/c.json ; ignore_errors=no ; start_time=[n/a] }",
			[]string{"/home/me/my apps/layerdeck", "run", "--config", "/home/me/c.json"}},
		{"{ path=/opt/a;b/layerdeck ; argv[]=/opt/a;b/layerdeck run ; ignore_errors=no }",
			[]string{"/opt/a;b/layerdeck", "run"}},
		{"[Unit]\nDescription=x\n\n[Service]\nExecStart=/opt/layerdeck run --config /c.json\n",
			[]string{"/opt/layerdeck", "run", "--config", "/c.json"}},
		{"[Service]\nExecStart=-\"/home/me/my apps/layerdeck\" run --config \"/home/me/a \\\"b\\\".json\"\n",
			[]string{"/home/me/my apps/layerdeck", "run", "--config", `/home/me/a "b".json`}},
		{"[Service]\nExecStart=/x 'it is' \"unclosed\n", []string{"/x", "'it", "is'", `"unclosed`}},
		{"[Service]\nType=simple\n", nil},
		{"", nil},
	} {
		if got := service.ExecStartArgv(c.text); !reflect.DeepEqual(got, c.want) {
			t.Errorf("ExecStartArgv(%q) = %q, want %q", c.text, got, c.want)
		}
	}
}

func TestReadPlistTakesTheLabelAndTheProgramArguments(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "launchd.plist"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := service.ReadPlist(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := service.Plist{Label: "app.layerdeck.layerdeck",
		ProgramArguments: []string{"/Users/a b/bin/layerdeck", "run", "--config", "/Users/a b/cfg & <x>.json"}}
	if !reflect.DeepEqual(p, want) {
		t.Errorf("ReadPlist = %+v, want %+v", p, want)
	}
	for _, bad := range []string{"bplist00\x00\x01binary", "<plist><dict><key>Label</key>", "not xml at all"} {
		if _, err := service.ReadPlist([]byte(bad)); err == nil {
			t.Errorf("ReadPlist(%q) read it", bad)
		}
	}
}

func TestAUnitFileIsManagedElsewhereWhenItIsALinkOrCannotBeWritten(t *testing.T) {
	dir := t.TempDir()
	own := filepath.Join(dir, "layerdeck.service")
	if err := os.WriteFile(own, []byte("[Service]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if service.ManagedElsewhere(own) || service.ManagedElsewhere(filepath.Join(dir, "missing.service")) {
		t.Error("a file Layerdeck can write, or none, is managed elsewhere")
	}
	if runtime.GOOS == "windows" {
		t.Skip("a symlink needs a privilege on Windows, and a Windows task is never managed elsewhere")
	}
	// home-manager's unit: a link into the Nix store.
	store := filepath.Join(dir, "nix", "store", "abc-home-manager-files", "layerdeck.service")
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(store, []byte("[Service]\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked.service")
	if err := os.Symlink(store, link); err != nil {
		t.Fatal(err)
	}
	if !service.ManagedElsewhere(link) {
		t.Error("a link into the Nix store is not managed elsewhere")
	}
	dangling := filepath.Join(dir, "dangling.service")
	if err := os.Symlink(filepath.Join(dir, "gone"), dangling); err != nil {
		t.Fatal(err)
	}
	if !service.ManagedElsewhere(dangling) {
		t.Error("a link to nowhere is not managed elsewhere")
	}
	if os.Geteuid() == 0 {
		t.Skip("root may write any file")
	}
	if err := os.Chmod(own, 0o444); err != nil {
		t.Fatal(err)
	}
	if !service.ManagedElsewhere(own) {
		t.Error("a file this user cannot write is not managed elsewhere")
	}
}

func TestRunsProgramComparesPathsWithLinksResolved(t *testing.T) {
	dir := t.TempDir()
	program := filepath.Join(dir, "store", "layerdeck")
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !service.RunsProgram([]string{program, "run"}, program) {
		t.Error("the same path does not run the program")
	}
	if service.RunsProgram([]string{"/usr/bin/other", "run", "layerdeck"}, program) {
		t.Error("another program runs it")
	}
	if runtime.GOOS == "windows" {
		return
	}
	profile := filepath.Join(dir, "profile", "bin", "layerdeck")
	if err := os.MkdirAll(filepath.Dir(profile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(program, profile); err != nil {
		t.Fatal(err)
	}
	if !service.RunsProgram([]string{profile, "run"}, program) {
		t.Error("a link to the program does not run it")
	}
}
