package service_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/service/servicetest"
)

func agentPath(f *fixture) string {
	return filepath.Join(f.env.Home, "Library", "LaunchAgents", "app.layerdeck.layerdeck.plist")
}

// testdata/launchd.plist is what Python's plistlib.dumps(sort_keys=True)
// writes for this agent (Python 3.12).
func TestTheLaunchdPlistIsPlistlibsByteForByte(t *testing.T) {
	want, err := os.ReadFile(filepath.Join("testdata", "launchd.plist"))
	if err != nil {
		t.Fatal(err)
	}
	env := service.Env{Home: "/Users/a b", Program: "/Users/a b/bin/layerdeck", Config: "/Users/a b/cfg & <x>.json"}
	if runtime.GOOS == "windows" {
		t.Skip("the log's path is joined with the OS separator")
	}
	if got := service.LaunchdPlist(env); string(got) != string(want) {
		t.Errorf("plist:\n%s\nwant:\n%s", got, want)
	}
}

func TestLaunchdInstallWritesTheAgentAndBootstrapsIt(t *testing.T) {
	f := newFixture(t)
	m := f.manager("darwin")
	if m.Name() != service.Launchd || m.Unit() != "app.layerdeck.layerdeck" {
		t.Fatalf("manager %s %s", m.Name(), m.Unit())
	}
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, agentPath(f)); got != string(service.LaunchdPlist(f.env)) {
		t.Errorf("agent:\n%s", got)
	}
	if st, err := os.Stat(filepath.Join(f.env.Home, "Library", "Logs")); err != nil || !st.IsDir() {
		t.Errorf("no log folder: %v", err)
	}
	want := "launchctl bootout gui/501/app.layerdeck.layerdeck\nlaunchctl bootstrap gui/501 " + agentPath(f)
	if f.calls() != want {
		t.Errorf("calls:\n%s\nwant:\n%s", f.calls(), want)
	}
	if !strings.Contains(f.stdout.String(), "started app.layerdeck.layerdeck") {
		t.Errorf("stdout %q", f.stdout)
	}
}

func TestLaunchdBootstrapIsTriedAgainWhileTheOldJobGoes(t *testing.T) {
	f := newFixture(t)
	bootstrap := "launchctl bootstrap gui/501 " + agentPath(f)
	busy := servicetest.Result{Code: 5, Stderr: "Bootstrap failed: 5: Input/output error"}
	f.run.On(bootstrap, busy, servicetest.Result{})
	if err := f.manager("darwin").Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(f.calls(), bootstrap); n != 2 {
		t.Errorf("%d bootstraps", n)
	}
	g := newFixture(t)
	bootstrap = "launchctl bootstrap gui/501 " + agentPath(g)
	g.run.On(bootstrap, busy)
	err := g.manager("darwin").Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "Input/output error") || !strings.Contains(err.Error(), "see why in "+filepath.Join(g.env.Home, "Library", "Logs", "layerdeck.log")) {
		t.Fatalf("err %v", err)
	}
	if n := strings.Count(g.calls(), bootstrap); n != 3 {
		t.Errorf("%d bootstraps, want 3", n)
	}
}

func TestLaunchdInstallWithNoStartOnlyWritesTheAgent(t *testing.T) {
	f := newFixture(t)
	if err := f.manager("darwin").Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if f.calls() != "" || !strings.Contains(f.stdout.String(), "starts at your next login") {
		t.Errorf("calls %q, stdout %q", f.calls(), f.stdout)
	}
	if _, err := os.Stat(agentPath(f)); err != nil {
		t.Error(err)
	}
}

func TestLaunchdWithoutLaunchctl(t *testing.T) {
	f := newFixture(t)
	f.run.Missing("launchctl")
	m := f.manager("darwin")
	if err := m.Install(context.Background(), service.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "launchctl is not on this computer") {
		t.Errorf("install: %v", err)
	}
	if st := m.Status(context.Background()); st != service.NoneStatus() {
		t.Errorf("status %+v", st)
	}
}

func managedAgent(t *testing.T, f *fixture, program string) (link, target string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a symlink needs a privilege on Windows")
	}
	target = filepath.Join(f.env.Home, "nix", "store", "abc-nix-darwin", "app.layerdeck.layerdeck.plist")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	other := service.Env{Home: f.env.Home, Program: program, Config: "/etc/layerdeck.json"}
	text := strings.Replace(string(service.LaunchdPlist(other)), "<string>app.layerdeck.layerdeck</string>", "<string>org.nix.layerdeck</string>", 1)
	if err := os.WriteFile(target, []byte(text), 0o444); err != nil {
		t.Fatal(err)
	}
	link = agentPath(f)
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	return link, target
}

func TestLaunchdLeavesANixDarwinAgentAndKickstartsItByItsOwnLabel(t *testing.T) {
	f := newFixture(t)
	link, target := managedAgent(t, f, f.env.Program)
	m := f.manager("darwin")
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(link); got != target {
		t.Errorf("the link now points at %q", got)
	}
	if f.calls() != "launchctl kickstart -k gui/501/org.nix.layerdeck" {
		t.Errorf("calls:\n%s", f.calls())
	}
	if !strings.Contains(f.stderr.String(), "managed outside Layerdeck (nix-darwin, home-manager or a system package)") ||
		!strings.Contains(f.stderr.String(), "ProgramArguments where it is configured: '"+f.env.Program+"' run --config") {
		t.Errorf("stderr %q", f.stderr)
	}
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := m.Uninstall(context.Background()); err == nil || !strings.Contains(err.Error(), "will not delete it") {
		t.Errorf("uninstall: %v", err)
	}
	if strings.Contains(f.calls(), "bootout") {
		t.Errorf("calls:\n%s", f.calls())
	}
	f.run.On("launchctl print gui/501/org.nix.layerdeck", servicetest.Result{Out: "org.nix.layerdeck = {\n\tstate = running\n}\n"})
	want := control.Service{Manager: "launchd", Unit: "app.layerdeck.layerdeck", Path: link, State: "managed", Running: true}
	if st := m.Status(context.Background()); st != want {
		t.Errorf("status %+v, want %+v", st, want)
	}

	g := newFixture(t)
	managedAgent(t, g, "/opt/other/layerdeck")
	if err := g.manager("darwin").Install(context.Background(), service.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "leaves it alone") {
		t.Errorf("another program: %v", err)
	}
	if g.calls() != "" {
		t.Errorf("calls:\n%s", g.calls())
	}
}

func TestLaunchdUninstallAndRestart(t *testing.T) {
	f := newFixture(t)
	m := f.manager("darwin")
	if err := m.Restart(context.Background()); !errors.Is(err, service.ErrNotInstalled) {
		t.Fatalf("restart with nothing installed: %v", err)
	}
	if err := m.Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls() != "launchctl kickstart -k gui/501/app.layerdeck.layerdeck" {
		t.Errorf("calls:\n%s", f.calls())
	}
	// Not loaded: kickstart fails, and loading it starts it.
	f.run.On("launchctl kickstart -k gui/501/app.layerdeck.layerdeck", servicetest.Result{Code: 113, Stderr: "Could not find service"})
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(f.calls(), "launchctl bootstrap gui/501 "+agentPath(f)) {
		t.Errorf("calls:\n%s", f.calls())
	}
	// bootout fails when the agent is not loaded; it is removed anyway.
	f.run.On("launchctl bootout gui/501/app.layerdeck.layerdeck", servicetest.Result{Code: 3, Stderr: "No such process"})
	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(agentPath(f)); err == nil {
		t.Error("the agent is still there")
	}
	if st := m.Status(context.Background()); st.State != service.Missing || st.Running {
		t.Errorf("status %+v", st)
	}
	if err := m.Uninstall(context.Background()); err != nil || !strings.Contains(f.stdout.String(), "not installed; nothing to remove") {
		t.Errorf("uninstall again: %v %q", err, f.stdout)
	}
}
