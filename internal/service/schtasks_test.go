package service_test

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/service/servicetest"
)

// windowsFixture is a fixture whose program is layerdeck.exe with the
// launcher beside it.
func windowsFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.env.Program = filepath.Join(f.env.Home, "my apps", "layerdeck.exe")
	f.env.Config = filepath.Join(f.env.Home, "AppData", "Local", "Layerdeck", "config.v2.json")
	f.vars["LOCALAPPDATA"] = filepath.Join(f.env.Home, "AppData", "Local")
	f.vars["USERDOMAIN"] = "DESK"
	f.vars["USERNAME"] = "Me & Co"
	if err := os.MkdirAll(filepath.Dir(f.env.Program), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(f.env.Program), "layerdeck-bg.exe"), []byte("MZ"), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func fromUTF16(t *testing.T, raw []byte) string {
	t.Helper()
	if len(raw) < 2 || len(raw)%2 != 0 || binary.LittleEndian.Uint16(raw) != 0xFEFF {
		t.Fatalf("not UTF-16 LE with a byte order mark: % x", raw[:min(len(raw), 8)])
	}
	units := make([]uint16, 0, len(raw)/2-1)
	for i := 2; i < len(raw); i += 2 {
		units = append(units, binary.LittleEndian.Uint16(raw[i:]))
	}
	return string(utf16.Decode(units))
}

func TestTheTaskXMLIsPythonsWithTheLauncher(t *testing.T) {
	f := windowsFixture(t)
	dir := filepath.Dir(f.env.Program)
	want := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Layerdeck daemon (event stream, outbox and printers)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>DESK\Me &amp; Co</UserId>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <UserId>DESK\Me &amp; Co</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>` + filepath.Join(dir, "layerdeck-bg.exe") + `</Command>
      <Arguments>` + hint.JoinWindows([]string{"run", "--config", f.env.Config}) + `</Arguments>
    </Exec>
  </Actions>
</Task>
`
	if got := service.TaskXML(f.env); got != want {
		t.Errorf("task:\n%s\nwant:\n%s", got, want)
	}
	f.env.Config = `C:\Users\Me Co\cfg.json`
	if got := service.TaskXML(f.env); !strings.Contains(got, `<Arguments>run --config "C:\Users\Me Co\cfg.json"</Arguments>`) {
		t.Errorf("a config path with a space is not quoted:\n%s", got)
	}
	delete(f.vars, "USERDOMAIN")
	delete(f.vars, "USERNAME")
	if got := service.TaskXML(f.env); strings.Contains(got, "UserId") {
		t.Errorf("a UserId with no user:\n%s", got)
	}
}

func TestTaskInstallStagesTheXMLInUTF16AndRunsTheTask(t *testing.T) {
	f := windowsFixture(t)
	m := f.manager("windows")
	if m.Name() != service.TaskScheduler || m.Unit() != "Layerdeck" {
		t.Fatalf("manager %s %s", m.Name(), m.Unit())
	}
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	xmlPath := filepath.Join(f.env.Home, "AppData", "Local", "Layerdeck", "layerdeck.xml")
	raw, err := os.ReadFile(xmlPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := fromUTF16(t, raw); got != strings.ReplaceAll(service.TaskXML(f.env), "\n", "\r\n") {
		t.Errorf("staged XML:\n%s", got)
	}
	want := "schtasks /End /TN Layerdeck\nschtasks /Create /TN Layerdeck /XML " + xmlPath + " /F\nschtasks /Run /TN Layerdeck"
	if f.calls() != want {
		t.Errorf("calls:\n%s\nwant:\n%s", f.calls(), want)
	}
	if !strings.Contains(f.stdout.String(), "started the task Layerdeck") {
		t.Errorf("stdout %q", f.stdout)
	}

	g := windowsFixture(t)
	if err := g.manager("windows").Install(context.Background(), service.InstallOptions{NoStart: true}); err != nil {
		t.Fatal(err)
	}
	// --no-start leaves a daemon that runs alone: /End would stop it.
	if strings.Contains(g.calls(), "/Run") || strings.Contains(g.calls(), "/End") {
		t.Errorf("calls %q", g.calls())
	}
	if want := "registered the task Layerdeck; it starts at your next sign-in, and a daemon it runs now keeps running until then; to start the new one now, run: " +
		hint.Command("service", "restart"); !strings.Contains(g.stdout.String(), want) {
		t.Errorf("stdout %q, want %q", g.stdout, want)
	}
}

// The task's state is never read from schtasks' text, which is in the
// language of Windows: whether it is there is /Query's exit code, and
// whether it runs is whether its daemon answers.
func TestTaskStatusDoesNotReadTranslatedText(t *testing.T) {
	f := windowsFixture(t)
	german := "\r\nOrdner: \\\r\nHostname:      DESK\r\nAufgabenname:  \\Layerdeck\r\nStatus:        Wird ausgeführt\r\n"
	f.run.On("schtasks /Query /TN Layerdeck", servicetest.Result{Out: german})
	f.run.On("schtasks /Query /TN Layerdeck /V /FO LIST", servicetest.Result{Out: german})
	for _, runs := range []bool{true, false} {
		asked := 0
		f.env.DaemonRuns = func(context.Context) bool { asked++; return runs }
		want := control.Service{Manager: "task scheduler", Unit: "Layerdeck", State: "installed", Running: runs}
		if st := f.manager("windows").Status(context.Background()); st != want || asked != 1 {
			t.Errorf("status %+v (asked %d), want %+v", st, asked, want)
		}
	}
	// No task: the daemon is not asked, whatever runs.
	g := windowsFixture(t)
	g.run.On("schtasks /Query /TN Layerdeck", servicetest.Result{Code: 1, Stderr: "FEHLER: Das System kann die angegebene Datei nicht finden."})
	g.env.DaemonRuns = func(context.Context) bool { t.Error("the daemon was asked with no task"); return true }
	if st := g.manager("windows").Status(context.Background()); st.State != service.Missing || st.Running {
		t.Errorf("status %+v", st)
	}
	if strings.Contains(f.calls()+g.calls(), "/V") {
		t.Errorf("the verbose list was read:\n%s", f.calls())
	}
}

func TestTaskInstallNeedsTheLauncherBesideLayerdeckExe(t *testing.T) {
	f := windowsFixture(t)
	if err := os.Remove(filepath.Join(filepath.Dir(f.env.Program), "layerdeck-bg.exe")); err != nil {
		t.Fatal(err)
	}
	err := f.manager("windows").Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "download layerdeck-bg_windows_amd64.exe from https://github.com/layerdeck/cli/releases/tag/v2.0.0-alpha.9, save it as "+filepath.Join(filepath.Dir(f.env.Program), "layerdeck-bg.exe")) {
		t.Fatalf("err %v", err)
	}
	if f.calls() != "" {
		t.Errorf("calls:\n%s", f.calls())
	}
	g := windowsFixture(t)
	g.env.Program = filepath.Join(filepath.Dir(g.env.Program), "layerdeck_windows_amd64.exe")
	if err := g.manager("windows").Install(context.Background(), service.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "rename it to layerdeck.exe") {
		t.Errorf("a release name: %v", err)
	}
}

func TestTaskInstallReportsAFailedRegistration(t *testing.T) {
	f := windowsFixture(t)
	xmlPath := filepath.Join(f.env.Home, "AppData", "Local", "Layerdeck", "layerdeck.xml")
	f.run.On("schtasks /Create /TN Layerdeck /XML "+xmlPath+" /F", servicetest.Result{Code: 1, Stderr: "ERROR: Access is denied."})
	err := f.manager("windows").Install(context.Background(), service.InstallOptions{})
	if err == nil || !strings.Contains(err.Error(), "could not register the task Layerdeck") || !strings.Contains(err.Error(), "Access is denied.") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(f.calls(), "/Run") {
		t.Errorf("calls:\n%s", f.calls())
	}
}

func TestTaskUninstallRestartAndStatus(t *testing.T) {
	f := windowsFixture(t)
	m := f.manager("windows")
	query := "schtasks /Query /TN Layerdeck"
	f.run.On(query, servicetest.Result{Code: 1, Stderr: "ERROR: The system cannot find the file specified."})
	if err := m.Restart(context.Background()); !errors.Is(err, service.ErrNotInstalled) {
		t.Fatalf("restart: %v", err)
	}
	if err := m.Uninstall(context.Background()); err != nil || !strings.Contains(f.stdout.String(), "not installed; nothing to remove") {
		t.Fatalf("uninstall: %v %q", err, f.stdout)
	}
	if st := m.Status(context.Background()); st != (control.Service{Manager: "task scheduler", Unit: "Layerdeck", State: "missing"}) {
		t.Errorf("status %+v", st)
	}

	g := windowsFixture(t)
	m = g.manager("windows")
	if err := m.Install(context.Background(), service.InstallOptions{}); err != nil {
		t.Fatal(err)
	}
	if st := m.Status(context.Background()); st != (control.Service{Manager: "task scheduler", Unit: "Layerdeck", State: "installed"}) {
		t.Errorf("status with no daemon %+v", st)
	}
	before := len(g.run.Calls())
	if err := m.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.run.Calls()[before:], "\n"); got != query+"\nschtasks /End /TN Layerdeck\nschtasks /Run /TN Layerdeck" {
		t.Errorf("restart calls:\n%s", got)
	}
	before = len(g.run.Calls())
	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(g.run.Calls()[before:], "\n"); got != query+"\nschtasks /End /TN Layerdeck\nschtasks /Delete /TN Layerdeck /F" {
		t.Errorf("uninstall calls:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(g.env.Home, "AppData", "Local", "Layerdeck", "layerdeck.xml")); err == nil {
		t.Error("the staged XML is still there")
	}
}
