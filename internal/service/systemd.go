package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

// SystemdUnit is the one systemd user unit. Python's units match
// layerdeck-*, so the pyz never touches it.
const SystemdUnit = "layerdeck.service"

// systemdWho is who manages a unit file Layerdeck did not write.
const systemdWho = "home-manager or a system package"

// lingerHint is how to keep a user service running while logged out.
const lingerHint = "To keep it running while you are logged out: loginctl enable-linger"

type systemdManager struct{ env Env }

func (m *systemdManager) Name() string { return Systemd }
func (m *systemdManager) Unit() string { return SystemdUnit }

// systemdSystemWho is who manages a unit in a system-wide folder.
const systemdSystemWho = "the system's own configuration: NixOS, or a system package"

// SystemdDirs is systemd_user_dirs: ~/.config/systemd/user, then
// $XDG_DATA_HOME/systemd/user (else ~/.local/share/systemd/user), which
// takes the unit when the first cannot be written.
func SystemdDirs(env Env) []string {
	data := env.getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(data) {
		data = filepath.Join(env.Home, ".local", "share")
	}
	return []string{filepath.Join(env.Home, ".config", "systemd", "user"), filepath.Join(data, "systemd", "user")}
}

// unitDir is a folder systemd reads user units from.
type unitDir struct {
	path   string
	system bool // system-wide: what is there is configured outside Layerdeck
}

// systemdLookup is the user unit search path, in systemd's order
// (systemd.unit(5)), less the runtime folders systemd fills itself: the
// two SystemdDirs, each followed by the system-wide folders it comes
// before.
func systemdLookup(env Env) []unitDir {
	user := SystemdDirs(env)
	dirs := []unitDir{{path: user[0]}}
	system := func(paths ...string) {
		for _, p := range paths {
			dirs = append(dirs, unitDir{path: env.inRoot(p), system: true})
		}
	}
	system(xdgDirs(env, "XDG_CONFIG_DIRS", "/etc/xdg")...)
	system("/etc/systemd/user", "/run/systemd/user")
	dirs = append(dirs, unitDir{path: user[1]})
	system(xdgDirs(env, "XDG_DATA_DIRS", "/usr/local/share:/usr/share")...)
	system("/usr/local/lib/systemd/user", "/usr/lib/systemd/user")
	return dirs
}

// xdgDirs is each absolute folder in the list $name (else fallback), with
// systemd/user added.
func xdgDirs(env Env, name, fallback string) []string {
	list := env.getenv(name)
	if list == "" {
		list = fallback
	}
	var out []string
	for _, d := range strings.Split(list, ":") {
		if strings.HasPrefix(d, "/") {
			out = append(out, filepath.Join(d, "systemd", "user"))
		}
	}
	return out
}

// find is where systemd takes the unit from: the first folder that holds
// it. Empty when none does.
func (m *systemdManager) find() unitDir {
	for _, d := range systemdLookup(m.env) {
		if p := filepath.Join(d.path, SystemdUnit); exists(p) {
			return unitDir{path: p, system: d.system}
		}
	}
	return unitDir{}
}

// systemUnit is the unit in the first system-wide folder that holds one,
// else "".
func (m *systemdManager) systemUnit() string {
	for _, d := range systemdLookup(m.env) {
		if p := filepath.Join(d.path, SystemdUnit); d.system && exists(p) {
			return p
		}
	}
	return ""
}

// managed is whether the unit found is configured outside Layerdeck.
func (u unitDir) managed() bool { return u.system || ManagedElsewhere(u.path) }

func (u unitDir) who() string {
	if u.system {
		return systemdSystemWho
	}
	return systemdWho
}

var unsafeSystemd = regexp.MustCompile(`[\s"'\\;]`)

// SystemdArg is _systemd_arg: one word of an ExecStart line, its
// specifiers (%) and variables ($) escaped, in double quotes when it
// holds white space, a quote, a backslash or a semicolon, or nothing.
func SystemdArg(arg string) string {
	return systemdQuote(strings.NewReplacer("%", "%%", "$", "$$").Replace(arg))
}

// SystemdEnv is one assignment of an Environment line. systemd expands
// specifiers there but no variables, so % is doubled and $ stays as it
// is; quoted as SystemdArg quotes.
func SystemdEnv(assignment string) string {
	return systemdQuote(strings.ReplaceAll(assignment, "%", "%%"))
}

func systemdQuote(word string) string {
	if word == "" || unsafeSystemd.MatchString(word) {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(word) + `"`
	}
	return word
}

func (m *systemdManager) execStart() string {
	argv := m.env.Argv()
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = SystemdArg(a)
	}
	return "ExecStart=" + strings.Join(words, " ")
}

// environment is the unit's Environment lines: LAYERDECK_SERVICE, so the
// website shows a service runs it, and XDG_STATE_HOME when it is set
// here, so the daemon keeps its outbox where the slicer hook does.
func (m *systemdManager) environment() []string {
	lines := []string{"Environment=LAYERDECK_SERVICE=1"}
	if x := m.env.getenv("XDG_STATE_HOME"); x != "" && filepath.IsAbs(x) {
		lines = append(lines, "Environment="+SystemdEnv("XDG_STATE_HOME="+x))
	}
	return lines
}

// Text is the unit file.
func (m *systemdManager) Text() string {
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=" + Description + "\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	b.WriteString(m.execStart() + "\n")
	for _, line := range m.environment() {
		b.WriteString(line + "\n")
	}
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=60\n\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=default.target\n")
	return b.String()
}

func (m *systemdManager) systemctl(ctx context.Context, args ...string) (string, error) {
	return m.env.Run.Run(ctx, append([]string{"systemctl", "--user"}, args...)...)
}

// session is service_manager_note for Linux: nil when systemctl is here
// and a systemd user session answers it.
func (m *systemdManager) session(ctx context.Context) error {
	byHand := ". Run the daemon by hand instead, and keep it running: " + hint.Command("run")
	if !m.env.Run.Has("systemctl") {
		return errors.New("no background service here: systemctl is not on this computer" + byHand)
	}
	if _, err := m.systemctl(ctx, "show-environment"); err != nil {
		return errors.New("no background service here: there is no systemd user session (a container, or a login without one)" + byHand)
	}
	return nil
}

func (m *systemdManager) Install(ctx context.Context, o InstallOptions) error {
	if err := m.env.refuseRoot("install"); err != nil {
		return err
	}
	if err := m.session(ctx); err != nil {
		return err
	}
	found := m.find()
	if found.path != "" && found.managed() {
		return m.installManaged(ctx, found, o)
	}
	if sys := m.systemUnit(); sys != "" {
		// found is Layerdeck's own copy, which overrides that one.
		return fmt.Errorf("%s is configured outside Layerdeck (%s) at %s, and Layerdeck's own copy %s overrides it. Remove that copy with: %s, then run: %s",
			SystemdUnit, systemdSystemWho, sys, found.path, hint.Command("service", "uninstall"), hint.Command("service", "install"))
	}
	path := found.path
	if path == "" {
		path = filepath.Join(SystemdDirs(m.env)[0], SystemdUnit)
	}
	written, err := m.write(path)
	if err != nil {
		return fmt.Errorf("could not write the unit file %s (%w). Make %s a folder this user can write, then run: %s",
			path, err, filepath.Dir(path), hint.Command("service", "install"))
	}
	if written != path {
		m.env.say(style.Info, fmt.Sprintf("%s cannot be written, so the unit went to %s, where systemd also looks", filepath.Dir(path), written))
	}
	m.env.say(style.Good, fmt.Sprintf("wrote %s", written))
	enable := m.canEnable(written)
	steps := [][]string{{"daemon-reload"}}
	if enable {
		steps = append(steps, []string{"enable", SystemdUnit})
	}
	if !o.NoStart {
		// restart, not enable --now: a unit that runs already would keep
		// its old definition.
		steps = append(steps, []string{"restart", SystemdUnit})
	}
	for _, step := range steps {
		if _, err := m.systemctl(ctx, step...); err != nil {
			return failed("set up "+SystemdUnit, err, m.logFix())
		}
	}
	switch {
	case !o.NoStart:
		m.env.say(style.Good, fmt.Sprintf("started %s", SystemdUnit))
	case enable:
		m.env.say(style.Info, fmt.Sprintf("%s starts at your next login", SystemdUnit))
	}
	if !enable {
		m.notAtLogin(written, o.NoStart)
	}
	m.offerLinger(ctx, !o.NoStart, o.Linger)
	return nil
}

// canEnable is whether `systemctl --user enable` can work: it makes the
// unit's login link in ~/.config/systemd/user/default.target.wants, so
// that folder must be one this user can write, whichever folder holds
// the unit.
func (m *systemdManager) canEnable(unit string) bool {
	dir := SystemdDirs(m.env)[0]
	if filepath.Dir(unit) == dir {
		return true
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	return writable(dir) == nil
}

// notAtLogin says that the unit, in the data folder, does not start at
// login, and how to make it.
func (m *systemdManager) notAtLogin(unit string, noStart bool) {
	dir := SystemdDirs(m.env)[0]
	now := "It runs now, but it"
	if noStart {
		now = "It"
	}
	m.env.warn(fmt.Sprintf("%s will not start at login by itself: `systemctl --user enable` makes its login link in %s, which this user cannot write, so Layerdeck did not run it. %s starts only with: %s\n"+
		"That folder is read-only when home-manager manages it. To start it at login, add this line to your home-manager config and switch:\n"+
		"  xdg.configFile.\"systemd/user/default.target.wants/%s\".source = config.lib.file.mkOutOfStoreSymlink %q;", //tui-text:allow a line of Nix to paste
		SystemdUnit, dir, now, hint.Command("service", "restart"), SystemdUnit, unit))
}

// logFix is where to see why the unit failed.
func (m *systemdManager) logFix() string {
	return "see why with: journalctl --user -u " + SystemdUnit
}

// write is _write_service_file: the unit goes to path, or, when that
// folder cannot be written, to the second folder systemd reads.
func (m *systemdManager) write(path string) (string, error) {
	targets := []string{path}
	if fallback := filepath.Join(SystemdDirs(m.env)[1], SystemdUnit); fallback != path {
		targets = append(targets, fallback)
	}
	text := []byte(m.Text())
	var err error
	for _, p := range targets {
		if err = writeFile(p, text); err == nil {
			return p, nil
		}
		if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, syscall.EROFS) {
			return "", err
		}
	}
	return "", err
}

// installManaged leaves a unit managed elsewhere as it is, says what to
// put in it, and restarts it when it runs this program.
func (m *systemdManager) installManaged(ctx context.Context, unit unitDir, o InstallOptions) error {
	m.env.warn(fmt.Sprintf("%s is managed outside Layerdeck (%s): %s%s. Layerdeck will not replace it. To run this layerdeck, give it these lines where it is configured:\n  %s",
		SystemdUnit, unit.who(), unit.path, linkTarget(unit.path), strings.Join(append([]string{m.execStart()}, m.environment()...), "\n  ")))
	if o.NoStart {
		return nil
	}
	if !m.runsProgram(ctx, unit.path) {
		return notRunning(SystemdUnit, unit.path, m.env.Program)
	}
	if _, err := m.systemctl(ctx, "daemon-reload"); err != nil {
		return failed("reload the systemd user units", err, m.logFix())
	}
	if _, err := m.systemctl(ctx, "restart", SystemdUnit); err != nil {
		return failed("restart "+SystemdUnit, err, m.logFix())
	}
	m.env.say(style.Good, fmt.Sprintf("restarted %s, which runs %s", SystemdUnit, m.env.Program))
	m.offerLinger(ctx, true, o.Linger)
	return nil
}

// runsProgram is whether the unit runs this program: as systemd sees it,
// or, when that does not show it (the unit is not loaded yet, or a word
// of its argv[] holds a space), as its file's ExecStart says, %h
// expanded.
func (m *systemdManager) runsProgram(ctx context.Context, path string) bool {
	if out, err := m.systemctl(ctx, "show", "-p", "ExecStart", "--value", SystemdUnit); err == nil {
		if RunsProgram(ExecStartArgv(out), m.env.Program) {
			return true
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return RunsProgram(ExecStartArgv(strings.ReplaceAll(string(raw), "%h", m.env.Home)), m.env.Program)
}

// offerLinger is _offer_linger: a user service stops when its user logs
// out, unless lingering is on.
func (m *systemdManager) offerLinger(ctx context.Context, started, linger bool) {
	if !started {
		m.env.say(style.Info, lingerHint)
		return
	}
	if m.env.User == "" {
		return
	}
	out, err := m.env.Run.Run(ctx, "loginctl", "show-user", m.env.User, "--property=Linger", "--value")
	if err != nil || strings.TrimSpace(out) != "no" {
		return // no loginctl (not systemd-logind), or lingering is on
	}
	if !linger && (m.env.Ask == nil || !m.env.Ask("Keep it running while you are logged out (loginctl enable-linger)?", true)) {
		m.env.say(style.Info, lingerHint)
		return
	}
	if _, err := m.env.Run.Run(ctx, "loginctl", "enable-linger"); err != nil {
		m.env.say(style.Warn, fmt.Sprintf("could not turn lingering on (%v). %s", err, lingerHint))
		return
	}
	m.env.say(style.Good, "it keeps running while you are logged out")
}

func (m *systemdManager) Uninstall(ctx context.Context) error {
	if err := m.env.refuseRoot("uninstall"); err != nil {
		return err
	}
	found := m.find()
	switch {
	case found.path == "":
		m.env.say(style.Info, fmt.Sprintf("%s is not installed. Nothing to remove", SystemdUnit))
		return nil
	case found.managed():
		return refuseDelete(SystemdUnit, found.who(), found.path)
	}
	path := found.path
	if _, err := m.systemctl(ctx, "disable", "--now", SystemdUnit); err != nil {
		return failed("stop "+SystemdUnit, err, "the unit file "+path+" is left in place. Once the service is stopped, delete it by hand")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stopped %s, but could not delete %s (%w). Delete it by hand", SystemdUnit, path, err)
	}
	// systemd forgets the deleted unit; nothing depends on it, so a
	// failure here changes nothing.
	_, _ = m.systemctl(ctx, "daemon-reload")
	m.env.say(style.Good, fmt.Sprintf("removed %s", path))
	if sys := m.systemUnit(); sys != "" {
		m.env.say(style.Warn, fmt.Sprintf("%s is still configured outside Layerdeck (%s) at %s. Remove it there", SystemdUnit, systemdSystemWho, sys))
	}
	return nil
}

// Restart restarts the unit, and starts it when it is stopped or failed:
// try-restart would leave those as they are. It queues the job and does
// not wait for it (--no-block); status shows how the start went.
func (m *systemdManager) Restart(ctx context.Context) error {
	if err := m.env.refuseRoot("restart"); err != nil {
		return err
	}
	found := m.find()
	if found.path == "" {
		return ErrNotInstalled
	}
	if err := m.session(ctx); err != nil {
		return err
	}
	if found.managed() && !m.runsProgram(ctx, found.path) {
		return notRunning(SystemdUnit, found.path, m.env.Program)
	}
	out, _ := m.systemctl(ctx, "is-active", SystemdUnit)
	was := strings.TrimSpace(out)
	if _, err := m.systemctl(ctx, "daemon-reload"); err != nil {
		return failed("reload the systemd user units", err, m.logFix())
	}
	// A unit that failed too often in a row refuses to start until its
	// failure is reset; one that has not failed is left as it is.
	_, _ = m.systemctl(ctx, "reset-failed", SystemdUnit)
	if _, err := m.systemctl(ctx, "restart", "--no-block", SystemdUnit); err != nil {
		return failed("restart "+SystemdUnit, err, m.logFix())
	}
	switch was {
	case "active", "activating", "reloading", "refreshing":
		m.env.say(style.Good, fmt.Sprintf("restarted %s", SystemdUnit))
	case "failed":
		m.env.say(style.Warn, fmt.Sprintf("started %s, which had failed. If it fails again, %s", SystemdUnit, m.logFix()))
	default:
		m.env.say(style.Good, fmt.Sprintf("started %s, which was stopped", SystemdUnit))
	}
	return nil
}

// Status is the unit as systemd reports it. With systemctl here but no
// user session (su, a container) nothing can start the unit, so it is
// NoneStatus, whose fix is to run the daemon by hand.
func (m *systemdManager) Status(ctx context.Context) control.Service {
	if !m.env.Run.Has("systemctl") {
		return NoneStatus()
	}
	if _, err := m.systemctl(ctx, "show-environment"); err != nil {
		return NoneStatus()
	}
	st := control.Service{Manager: Systemd, Unit: SystemdUnit, State: Missing}
	switch found := m.find(); {
	case found.path == "":
	case found.managed():
		st.State, st.Path = Managed, found.path
	default:
		st.State, st.Path = Installed, found.path
	}
	out, err := m.systemctl(ctx, "is-active", SystemdUnit)
	st.Running = err == nil && strings.TrimSpace(out) == "active"
	return st
}
