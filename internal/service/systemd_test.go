package service_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/service/servicetest"
)

// fixture is a Manager's world: a temporary home, a fake runner and the
// output it wrote.
type fixture struct {
	env            service.Env
	run            *servicetest.Fake
	vars           map[string]string
	stdout, stderr *bytes.Buffer
	asked          []string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	f := &fixture{run: servicetest.New(), vars: map[string]string{}, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
	f.env = service.Env{
		Run: f.run, Home: home,
		Program: filepath.Join(home, "my apps", "layerdeck"),
		Config:  filepath.Join(home, ".config", "layerdeck", "config.v2.json"),
		Getenv:  func(name string) string { return f.vars[name] },
		UID:     501, User: "me", Version: "2.0.0-alpha.9",
		Stdout: f.stdout, Stderr: f.stderr,
		Sleep: func(time.Duration) {},
	}
	// Commands in messages name the program the unit runs.
	t.Cleanup(hint.SetProgram(f.env.Program))
	return f
}

func (f *fixture) manager(goos string) service.Manager { return service.For(goos, f.env) }

func (f *fixture) calls() string { return strings.Join(f.run.Calls(), "\n") }

func (f *fixture) answerAsk(yes bool) {
	f.env.Ask = func(q string, def bool) bool {
		f.asked = append(f.asked, q)
		return yes
	}
}

func userUnit(f *fixture) string {
	return filepath.Join(f.env.Home, ".config", "systemd", "user", "layerdeck.service")
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSystemdArgQuotesAsPythonDoes(t *testing.T) {
	for in, want := range map[string]string{
		"/usr/bin/layerdeck": "/usr/bin/layerdeck",
		"/home/me/my apps/x": `"/home/me/my apps/x"`,
		"50%":                "50%%",
		"$HOME/x":            "$$HOME/x",
		"":                   `""`,
		`say "hi"`:           `"say \"hi\""`,
		`C:\x`:               `"C:\\x"`,
		"a;b":                `"a;b"`,
		"it's":               `"it's"`,
		"tab\there":          "\"tab\there\"",
	} {
		if got := service.SystemdArg(in); got != want {
			t.Errorf("SystemdArg(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestSystemdInstallWritesTheUnitAndStartsIt(t *testing.T) {
	f := newFixture(t)
	f.vars["XDG_STATE_HOME"] = filepath.Join(f.env.Home, "state 100%")
	f.run.On("loginctl show-user me --property=Linger --value", servicetest.Result{Out: "yes\n"})
	m := f.manager("linux")
	if m.Name() != service.Systemd || m.Unit() != "layerdeck.service" {
		t.Fatalf("manager %s %s", m.Name(), m.Unit())
	}
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	home := f.env.Home
	want := "[Unit]\n" +
		"Description=Layerdeck daemon (event stream, outbox and printers)\n" +
		"After=network-online.target\n" +
		"Wants=network-online.target\n" +
		"\n" +
		"[Service]\n" +
		"Type=simple\n" +
		`ExecStart="` + home + `/my apps/layerdeck" run --config ` + home + "/.config/layerdeck/config.v2.json\n" +
		"Environment=LAYERDECK_SERVICE=1\n" +
		`Environment="XDG_STATE_HOME=` + home + `/state 100%%"` + "\n" +
		"Restart=on-failure\n" +
		"RestartSec=60\n" +
		"\n" +
		"[Install]\n" +
		"WantedBy=default.target\n"
	if runtime.GOOS == "windows" {
		t.Skip("the unit's paths are POSIX ones")
	}
	if got := read(t, userUnit(f)); got != want {
		t.Errorf("unit:\n%s\nwant:\n%s", got, want)
	}
	wantCalls := "systemctl --user show-environment\n" +
		"systemctl --user daemon-reload\n" +
		"systemctl --user enable layerdeck.service\n" +
		"systemctl --user restart layerdeck.service\n" +
		"loginctl show-user me --property=Linger --value"
	if f.calls() != wantCalls {
		t.Errorf("calls:\n%s\nwant:\n%s", f.calls(), wantCalls)
	}
	if !strings.Contains(f.stdout.String(), "wrote "+userUnit(f)) || !strings.Contains(f.stdout.String(), "started layerdeck.service") {
		t.Errorf("stdout %q", f.stdout)
	}
	// The unit's own ExecStart reads back as the argv it was made from.
	if got := service.ExecStartArgv(want); !reflect.DeepEqual(got, f.env.Argv()) {
		t.Errorf("ExecStart reads back as %q, want %q", got, f.env.Argv())
	}
}

func TestSystemdInstallWithoutAUserSessionRefusesAndSaysHowToRunByHand(t *testing.T) {
	f := newFixture(t)
	f.run.On("systemctl --user show-environment", servicetest.Result{Code: 1, Stderr: "Failed to connect to bus: No medium found"})
	err := f.manager("linux").Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "no systemd user session") || !strings.Contains(err.Error(), "keep it running: "+hint.Command("run")) {
		t.Fatalf("err %v", err)
	}
	if _, err := os.Lstat(userUnit(f)); err == nil {
		t.Error("the unit was written with no session to run it")
	}
	g := newFixture(t)
	g.run.Missing("systemctl")
	if err := g.manager("linux").Install(context.Background(), service.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "systemctl is not on this computer") {
		t.Errorf("no systemctl: %v", err)
	}
}

func TestSystemdInstallFallsBackToTheDataFolder(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder this user cannot write")
	}
	f := newFixture(t)
	dir := filepath.Dir(userUnit(f))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	f.vars["XDG_DATA_HOME"] = filepath.Join(f.env.Home, "data")
	m := f.manager("linux")
	if err := m.Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	fallback := filepath.Join(f.env.Home, "data", "systemd", "user", "layerdeck.service")
	if !strings.Contains(read(t, fallback), "ExecStart=") {
		t.Fatal("no unit in the data folder")
	}
	if !strings.Contains(f.stdout.String(), dir+" cannot be written, so the unit went to "+fallback) {
		t.Errorf("stdout %q", f.stdout)
	}
	// Lookup finds it there, as systemd does.
	if st := m.Status(context.Background()); st.State != service.Installed || st.Path != fallback {
		t.Errorf("status %+v", st)
	}
}

func TestSystemdInstallWithNoStartEnablesItForTheNextLogin(t *testing.T) {
	f := newFixture(t)
	if err := f.manager("linux").Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(f.calls(), "restart") || !strings.Contains(f.calls(), "enable layerdeck.service") || strings.Contains(f.calls(), "loginctl") {
		t.Errorf("calls:\n%s", f.calls())
	}
	if out := f.stdout.String(); !strings.Contains(out, "starts at your next login") || !strings.Contains(out, "loginctl enable-linger") {
		t.Errorf("stdout %q", out)
	}
}

func TestSystemdInstallReportsAFailedStep(t *testing.T) {
	f := newFixture(t)
	f.run.On("systemctl --user restart layerdeck.service", servicetest.Result{Code: 1, Stderr: "Job for layerdeck.service failed."})
	err := f.manager("linux").Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "exited 1 (Job for layerdeck.service failed.)") || !strings.Contains(err.Error(), "journalctl --user -u layerdeck.service") {
		t.Fatalf("err %v", err)
	}
}

func TestSystemdLingering(t *testing.T) {
	show := "loginctl show-user me --property=Linger --value"
	cases := []struct {
		name   string
		state  string // what loginctl says Linger is
		setup  func(f *fixture)
		linger bool
		turned bool
		hint   bool
	}{
		{"--linger turns it on without asking", "no", func(f *fixture) {}, true, true, false},
		{"a terminal is asked, and yes turns it on", "no", func(f *fixture) { f.answerAsk(true) }, false, true, false},
		{"no is respected and the way is shown", "no", func(f *fixture) { f.answerAsk(false) }, false, false, true},
		{"without a terminal the way is shown", "no", func(f *fixture) {}, false, false, true},
		{"already on", "yes", func(f *fixture) {}, true, false, false},
		{"no loginctl is silent", "no", func(f *fixture) { f.run.Missing("loginctl") }, true, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.run.On(show, servicetest.Result{Out: c.state + "\n"})
			c.setup(f)
			if err := f.manager("linux").Install(context.Background(), service.InstallOptions{Linger: c.linger}); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(f.calls(), "loginctl enable-linger"); got != c.turned {
				t.Errorf("enable-linger run: %v, want %v\n%s", got, c.turned, f.calls())
			}
			if got := strings.Contains(f.stdout.String(), "To keep it running while you are logged out: loginctl enable-linger"); got != c.hint {
				t.Errorf("hint shown: %v, want %v\n%s", got, c.hint, f.stdout)
			}
		})
	}
}

// managedUnit is the owner's machine: ~/.config/systemd/user/layerdeck.service
// is home-manager's link into the Nix store, which nobody may write.
func managedUnit(t *testing.T, f *fixture, execStart string) (link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a symlink needs a privilege on Windows")
	}
	target = filepath.Join(f.env.Home, "nix", "store", "abc-home-manager-files", "layerdeck.service")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("[Service]\nExecStart="+execStart+"\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	link = userUnit(f)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link, target
}

func stillLinked(t *testing.T, link, target string) {
	t.Helper()
	if got, err := os.Readlink(link); err != nil || got != target {
		t.Errorf("the link is now %q (%v), want it left pointing at %s", got, err, target)
	}
	if !strings.HasPrefix(read(t, target), "[Service]\nExecStart=") {
		t.Error("the Nix store file was changed")
	}
}

func TestSystemdLeavesAHomeManagerUnitAndRestartsItWhenItRunsThisProgram(t *testing.T) {
	f := newFixture(t)
	program := filepath.Join(f.env.Home, "nix", "store", "xyz-layerdeck", "bin", "layerdeck")
	if err := os.MkdirAll(filepath.Dir(program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.env.Program = program
	link, target := managedUnit(t, f, program+" run")
	f.run.On("systemctl --user show -p ExecStart --value layerdeck.service",
		servicetest.Result{Out: "{ path=" + program + " ; argv[]=" + program + " run ; ignore_errors=no }\n"})
	f.run.On("loginctl show-user me --property=Linger --value", servicetest.Result{Out: "yes\n"})
	m := f.manager("linux")
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	stillLinked(t, link, target)
	stderr := f.stderr.String()
	for _, want := range []string{"layerdeck.service is managed outside Layerdeck (home-manager or a system package)",
		"(a link to " + target + ")", "Layerdeck will not replace it",
		"\n  ExecStart=" + program + " run --config " + f.env.Config + "\n  Environment=LAYERDECK_SERVICE=1\n"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, stderr)
		}
	}
	if !strings.Contains(f.calls(), "systemctl --user daemon-reload\nsystemctl --user restart layerdeck.service") || strings.Contains(f.calls(), "enable") {
		t.Errorf("calls:\n%s", f.calls())
	}
	if !strings.Contains(f.stdout.String(), "restarted layerdeck.service, which runs "+program) {
		t.Errorf("stdout %q", f.stdout)
	}
	if st := m.Status(context.Background()); st.State != service.Managed || st.Path != link {
		t.Errorf("status %+v", st)
	}

	// restart restarts it too, and uninstall refuses to delete it.
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := m.Uninstall(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Layerdeck will not delete it; remove it where it is configured") {
		t.Errorf("uninstall: %v", err)
	}
	if strings.Contains(f.calls(), "disable") {
		t.Errorf("uninstall stopped it:\n%s", f.calls())
	}
	stillLinked(t, link, target)
}

func TestSystemdLeavesAManagedUnitThatRunsAnotherProgramAlone(t *testing.T) {
	f := newFixture(t)
	// Not loaded yet: systemd shows nothing, so the file is read, %h
	// expanded.
	link, target := managedUnit(t, f, "%h/bin/other-layerdeck run")
	m := f.manager("linux")
	err := m.Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "does not run "+f.env.Program+", so Layerdeck leaves it alone") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(f.calls(), "restart") {
		t.Errorf("it was restarted:\n%s", f.calls())
	}
	if err := m.Restart(context.Background()); err == nil || !strings.Contains(err.Error(), "leaves it alone") {
		t.Errorf("restart: %v", err)
	}
	stillLinked(t, link, target)

	// With %h expanded, the file names a program in this home.
	f.env.Program = filepath.Join(f.env.Home, "bin", "other-layerdeck")
	if err := f.manager("linux").Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Errorf("a unit that runs %%h/bin/other-layerdeck does not run %s: %v", f.env.Program, err)
	}
}

func TestSystemdInstallWithNoStartOnlyExplainsAManagedUnit(t *testing.T) {
	f := newFixture(t)
	link, target := managedUnit(t, f, "/elsewhere/layerdeck run")
	if err := f.manager("linux").Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls() != "systemctl --user show-environment" {
		t.Errorf("calls:\n%s", f.calls())
	}
	stillLinked(t, link, target)
}

func TestSystemdUninstall(t *testing.T) {
	f := newFixture(t)
	m := f.manager("linux")
	if err := m.Uninstall(context.Background()); err != nil || !strings.Contains(f.stdout.String(), "not installed; nothing to remove") || f.calls() != "" {
		t.Fatalf("nothing installed: %v %q %q", err, f.stdout, f.calls())
	}
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	f.run.On("systemctl --user disable --now layerdeck.service", servicetest.Result{Code: 1, Stderr: "Failed to connect to bus"}, servicetest.Result{})
	if err := m.Uninstall(context.Background()); err == nil || !strings.Contains(err.Error(), "is left in place") {
		t.Fatalf("a failed stop: %v", err)
	}
	if _, err := os.Stat(userUnit(f)); err != nil {
		t.Fatal("the unit was deleted although it was not stopped")
	}
	before := len(f.run.Calls())
	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.run.Calls()[before:], "\n"); got != "systemctl --user disable --now layerdeck.service\nsystemctl --user daemon-reload" {
		t.Errorf("calls:\n%s", got)
	}
	if _, err := os.Lstat(userUnit(f)); err == nil {
		t.Error("the unit is still there")
	}
	if !strings.Contains(f.stdout.String(), "removed "+userUnit(f)) {
		t.Errorf("stdout %q", f.stdout)
	}
}

func TestSystemdRestart(t *testing.T) {
	f := newFixture(t)
	m := f.manager("linux")
	if err := m.Restart(context.Background()); !errors.Is(err, service.ErrNotInstalled) {
		t.Fatalf("nothing installed: %v", err)
	}
	if err := m.Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	before := len(f.run.Calls())
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.run.Calls()[before:], "\n"); got != "systemctl --user daemon-reload\nsystemctl --user try-restart --no-block layerdeck.service" {
		t.Errorf("calls:\n%s", got)
	}
}

func TestSystemdStatus(t *testing.T) {
	f := newFixture(t)
	m := f.manager("linux")
	if st := m.Status(context.Background()); st != (control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "missing"}) {
		t.Errorf("nothing installed: %+v", st)
	}
	f.run.On("systemctl --user show-environment", servicetest.Result{Code: 1})
	if st := m.Status(context.Background()); st != service.NoneStatus() {
		t.Errorf("no session: %+v", st)
	}
	g := newFixture(t)
	g.run.Missing("systemctl")
	if st := g.manager("linux").Status(context.Background()); st != service.NoneStatus() {
		t.Errorf("no systemctl: %+v", st)
	}
	h := newFixture(t)
	if err := h.manager("linux").Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	h.run.On("systemctl --user is-active layerdeck.service", servicetest.Result{Out: "active\n"})
	want := control.Service{Manager: "systemd", Unit: "layerdeck.service", Path: userUnit(h), State: "installed", Running: true}
	if st := h.manager("linux").Status(context.Background()); st != want {
		t.Errorf("status %+v, want %+v", st, want)
	}
}
