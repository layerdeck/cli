package service

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

// TaskName is the one scheduled task. Python's tasks are named
// "Layerdeck layerdeck-*", so the pyz never touches it.
const TaskName = "Layerdeck"

// Launcher is the Windows GUI-subsystem program the task starts: it runs
// layerdeck.exe, next to it, with no console window.
const Launcher = "layerdeck-bg.exe"

// LauncherAsset is the launcher's name on a release.
const LauncherAsset = "layerdeck-bg_windows_amd64.exe"

type taskManager struct{ env Env }

func (m *taskManager) Name() string { return TaskScheduler }
func (m *taskManager) Unit() string { return TaskName }

// TaskXMLPath is where the task's XML is staged for schtasks.
func TaskXMLPath(env Env) string {
	base := env.getenv("LOCALAPPDATA")
	if base == "" {
		base = filepath.Join(env.Home, "AppData", "Local")
	}
	return filepath.Join(base, "Layerdeck", "layerdeck.xml")
}

func (m *taskManager) launcher() string { return filepath.Join(filepath.Dir(m.env.Program), Launcher) }

func (m *taskManager) log() string {
	return filepath.Join(filepath.Dir(m.env.Program), "layerdeck_print.log")
}

func (m *taskManager) logFix() string { return "see why in " + m.log() }

var taskEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// TaskXML is Python's _task_xml: started at this user's sign-in, as this
// user with least privilege, never stopped for batteries or a time
// limit. It starts the launcher with `run --config <config>`.
// RestartOnFailure tries again every minute when the task fails to
// launch; it does not see the program's exit code, so the launcher
// starts a daemon that crashed again itself.
func TaskXML(env Env) string {
	user := strings.Trim(env.getenv("USERDOMAIN")+`\`+env.getenv("USERNAME"), `\`)
	userLine := ""
	if user != "" {
		userLine = "      <UserId>" + taskEscape.Replace(user) + "</UserId>\n"
	}
	launcher := filepath.Join(filepath.Dir(env.Program), Launcher)
	args := hint.JoinWindows(env.Argv()[1:])
	return `<?xml version="1.0" encoding="UTF-16"?>` + "\n" +
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\n" +
		"  <RegistrationInfo>\n" +
		"    <Description>" + taskEscape.Replace(Description) + "</Description>\n" +
		"  </RegistrationInfo>\n" +
		"  <Triggers>\n" +
		"    <LogonTrigger>\n" +
		"      <Enabled>true</Enabled>\n" +
		userLine +
		"    </LogonTrigger>\n" +
		"  </Triggers>\n" +
		"  <Principals>\n" +
		`    <Principal id="Author">` + "\n" +
		userLine +
		"      <LogonType>InteractiveToken</LogonType>\n" +
		"      <RunLevel>LeastPrivilege</RunLevel>\n" +
		"    </Principal>\n" +
		"  </Principals>\n" +
		"  <Settings>\n" +
		"    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n" +
		"    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n" +
		"    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n" +
		"    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\n" +
		"    <RestartOnFailure>\n" +
		"      <Interval>PT1M</Interval>\n" +
		"      <Count>999</Count>\n" +
		"    </RestartOnFailure>\n" +
		"  </Settings>\n" +
		`  <Actions Context="Author">` + "\n" +
		"    <Exec>\n" +
		"      <Command>" + taskEscape.Replace(launcher) + "</Command>\n" +
		"      <Arguments>" + taskEscape.Replace(args) + "</Arguments>\n" +
		"    </Exec>\n" +
		"  </Actions>\n" +
		"</Task>\n"
}

// UTF16 is text as Python's encoding="utf-16" writes it on Windows: a
// byte order mark, little-endian, each line ended by CR LF.
func UTF16(text string) []byte {
	units := utf16.Encode([]rune(strings.ReplaceAll(text, "\n", "\r\n")))
	out := make([]byte, 0, 2+2*len(units))
	out = binary.LittleEndian.AppendUint16(out, 0xFEFF)
	for _, u := range units {
		out = binary.LittleEndian.AppendUint16(out, u)
	}
	return out
}

func (m *taskManager) schtasks(ctx context.Context, args ...string) (string, error) {
	return m.env.Run.Run(ctx, append([]string{"schtasks"}, args...)...)
}

// ready says why the task cannot start the daemon, or nil.
func (m *taskManager) ready() error {
	install := hint.Command("service", "install")
	if !m.env.Run.Has("schtasks") {
		return errors.New("no background service here: schtasks is not on this computer. Run the daemon by hand instead, and keep it running: " + hint.Command("run"))
	}
	if !strings.EqualFold(filepath.Base(m.env.Program), "layerdeck.exe") {
		return fmt.Errorf("this program is %s, but %s starts layerdeck.exe from its own folder. Rename it to layerdeck.exe, then run: %s",
			m.env.Program, Launcher, install)
	}
	if st, err := os.Stat(m.launcher()); err != nil || st.IsDir() {
		from := "the release this layerdeck came from"
		if m.env.Version != "" && m.env.Version != "dev" {
			from = "https://github.com/layerdeck/cli/releases/tag/v" + m.env.Version
		}
		return fmt.Errorf("%s is not next to this program (%s): the task starts the daemon through it, so no window opens at each sign-in. Download %s from %s, save it as %s, then run: %s",
			Launcher, m.launcher(), LauncherAsset, from, m.launcher(), install)
	}
	return nil
}

func (m *taskManager) Install(ctx context.Context, o InstallOptions) error {
	if err := m.ready(); err != nil {
		return err
	}
	path := TaskXMLPath(m.env)
	if err := writeFile(path, UTF16(TaskXML(m.env))); err != nil {
		return fmt.Errorf("could not write the task's XML %s (%w). Make %s a folder this user can write, then run: %s",
			path, err, filepath.Dir(path), hint.Command("service", "install"))
	}
	m.env.say(style.Good, fmt.Sprintf("wrote %s", path))
	if !o.NoStart {
		// A task that runs keeps its old program: with IgnoreNew, /Run
		// would do nothing. One that does not run, or does not exist,
		// makes /End fail, which is fine.
		_, _ = m.schtasks(ctx, "/End", "/TN", TaskName)
	}
	if _, err := m.schtasks(ctx, "/Create", "/TN", TaskName, "/XML", path, "/F"); err != nil {
		return failed("register the task "+TaskName, err, "check that this user may make scheduled tasks, then run: "+hint.Command("service", "install"))
	}
	if o.NoStart {
		m.env.say(style.Info, fmt.Sprintf("registered the task %s. It starts at your next sign-in, and a daemon it runs now keeps running until then. To start the new one now, run: %s",
			TaskName, hint.Command("service", "restart")))
		return nil
	}
	if _, err := m.schtasks(ctx, "/Run", "/TN", TaskName); err != nil {
		return failed("start the task "+TaskName, err, m.logFix())
	}
	m.env.say(style.Good, fmt.Sprintf("started the task %s", TaskName))
	return nil
}

// installed is whether the task exists.
func (m *taskManager) installed(ctx context.Context) bool {
	_, err := m.schtasks(ctx, "/Query", "/TN", TaskName)
	return err == nil
}

func (m *taskManager) Uninstall(ctx context.Context) error {
	path := TaskXMLPath(m.env)
	if !m.env.Run.Has("schtasks") || !m.installed(ctx) {
		_ = os.Remove(path)
		m.env.say(style.Info, fmt.Sprintf("the task %s is not installed. Nothing to remove", TaskName))
		return nil
	}
	// Ending the launcher ends the daemon too (its job object).
	_, _ = m.schtasks(ctx, "/End", "/TN", TaskName)
	if _, err := m.schtasks(ctx, "/Delete", "/TN", TaskName, "/F"); err != nil {
		return failed("delete the task "+TaskName, err, "delete it in Task Scheduler by hand")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		m.env.warn(fmt.Sprintf("could not delete %s (%v). It is no longer used, so delete it by hand", path, err))
	}
	m.env.say(style.Good, fmt.Sprintf("removed the task %s", TaskName))
	return nil
}

func (m *taskManager) Restart(ctx context.Context) error {
	if !m.env.Run.Has("schtasks") || !m.installed(ctx) {
		return ErrNotInstalled
	}
	_, _ = m.schtasks(ctx, "/End", "/TN", TaskName)
	if _, err := m.schtasks(ctx, "/Run", "/TN", TaskName); err != nil {
		return failed("start the task "+TaskName, err, m.logFix())
	}
	m.env.say(style.Good, fmt.Sprintf("restarted the task %s", TaskName))
	return nil
}

// Status is the task as Task Scheduler and the daemon report it. The
// task's own state is in the language of Windows (`Status: Running` in
// English only), so it is never read: the exit code of /Query says
// whether the task is there, and the control socket whether its daemon
// runs.
func (m *taskManager) Status(ctx context.Context) control.Service {
	if !m.env.Run.Has("schtasks") {
		return NoneStatus()
	}
	st := control.Service{Manager: TaskScheduler, Unit: TaskName, State: Missing}
	if !m.installed(ctx) {
		return st
	}
	st.State = Installed
	st.Running = m.env.DaemonRuns != nil && m.env.DaemonRuns(ctx)
	return st
}
