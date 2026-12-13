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

// path is where the unit is: the first folder that holds it, as systemd
// looks, else the first folder.
func (m *systemdManager) path() string {
	dirs := SystemdDirs(m.env)
	for _, d := range dirs {
		if p := filepath.Join(d, SystemdUnit); exists(p) {
			return p
		}
	}
	return filepath.Join(dirs[0], SystemdUnit)
}

var unsafeSystemd = regexp.MustCompile(`[\s"'\\;]`)

// SystemdArg is _systemd_arg: one word of an ExecStart or Environment
// line, its specifiers and variables escaped, in double quotes when it
// holds white space, a quote, a backslash or a semicolon, or nothing.
func SystemdArg(arg string) string {
	escaped := strings.NewReplacer("%", "%%", "$", "$$").Replace(arg)
	if escaped == "" || unsafeSystemd.MatchString(escaped) {
		escaped = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(escaped) + `"`
	}
	return escaped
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
		lines = append(lines, "Environment="+SystemdArg("XDG_STATE_HOME="+x))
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
	byHand := "; run the daemon by hand instead, and keep it running: " + hint.Command("run")
	if !m.env.Run.Has("systemctl") {
		return errors.New("no background service here: systemctl is not on this computer" + byHand)
	}
	if _, err := m.systemctl(ctx, "show-environment"); err != nil {
		return errors.New("no background service here: there is no systemd user session (a container, or a login without one)" + byHand)
	}
	return nil
}

func (m *systemdManager) Install(ctx context.Context, o InstallOptions) error {
	if err := m.session(ctx); err != nil {
		return err
	}
	path := m.path()
	if ManagedElsewhere(path) {
		return m.installManaged(ctx, path, o)
	}
	written, err := m.write(path)
	if err != nil {
		return fmt.Errorf("could not write the unit file %s (%w); make %s a folder this user can write, then run: %s",
			path, err, filepath.Dir(path), hint.Command("service", "install"))
	}
	if written != path {
		fmt.Fprintf(m.env.Stdout, "%s cannot be written, so the unit went to %s, where systemd also looks\n", filepath.Dir(path), written)
	}
	fmt.Fprintf(m.env.Stdout, "wrote %s\n", written)
	steps := [][]string{{"daemon-reload"}, {"enable", SystemdUnit}}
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
	if o.NoStart {
		fmt.Fprintf(m.env.Stdout, "%s starts at your next login\n", SystemdUnit)
	} else {
		fmt.Fprintf(m.env.Stdout, "started %s\n", SystemdUnit)
	}
	m.offerLinger(ctx, !o.NoStart, o.Linger)
	return nil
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
func (m *systemdManager) installManaged(ctx context.Context, path string, o InstallOptions) error {
	fmt.Fprintf(m.env.Stderr, "%s is managed outside Layerdeck (%s): %s%s. Layerdeck will not replace it. To run this layerdeck, give it these lines where it is configured:\n  %s\n",
		SystemdUnit, systemdWho, path, linkTarget(path), strings.Join(append([]string{m.execStart()}, m.environment()...), "\n  "))
	if o.NoStart {
		return nil
	}
	if !RunsProgram(m.unitArgv(ctx, path), m.env.Program) {
		return notRunning(SystemdUnit, path, m.env.Program)
	}
	if err := m.restartManaged(ctx, "restart"); err != nil {
		return err
	}
	fmt.Fprintf(m.env.Stdout, "restarted %s, which runs %s\n", SystemdUnit, m.env.Program)
	m.offerLinger(ctx, true, o.Linger)
	return nil
}

func (m *systemdManager) restartManaged(ctx context.Context, how ...string) error {
	if _, err := m.systemctl(ctx, "daemon-reload"); err != nil {
		return failed("reload the systemd user units", err, m.logFix())
	}
	if _, err := m.systemctl(ctx, append(how, SystemdUnit)...); err != nil {
		return failed("restart "+SystemdUnit, err, m.logFix())
	}
	return nil
}

// unitArgv is what the unit runs: systemd's own view of it, or, when it
// is not loaded yet, its file's ExecStart with %h expanded.
func (m *systemdManager) unitArgv(ctx context.Context, path string) []string {
	if out, err := m.systemctl(ctx, "show", "-p", "ExecStart", "--value", SystemdUnit); err == nil {
		if argv := ExecStartArgv(out); len(argv) > 0 {
			return argv
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return ExecStartArgv(strings.ReplaceAll(string(raw), "%h", m.env.Home))
}

// offerLinger is _offer_linger: a user service stops when its user logs
// out, unless lingering is on.
func (m *systemdManager) offerLinger(ctx context.Context, started, linger bool) {
	if !started {
		fmt.Fprintln(m.env.Stdout, lingerHint)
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
		fmt.Fprintln(m.env.Stdout, lingerHint)
		return
	}
	if _, err := m.env.Run.Run(ctx, "loginctl", "enable-linger"); err != nil {
		fmt.Fprintf(m.env.Stdout, "could not turn lingering on (%v). %s\n", err, lingerHint)
		return
	}
	fmt.Fprintln(m.env.Stdout, "it keeps running while you are logged out")
}

func (m *systemdManager) Uninstall(ctx context.Context) error {
	path := m.path()
	if !exists(path) {
		fmt.Fprintf(m.env.Stdout, "%s is not installed; nothing to remove\n", SystemdUnit)
		return nil
	}
	if ManagedElsewhere(path) {
		return refuseDelete(SystemdUnit, systemdWho, path)
	}
	if _, err := m.systemctl(ctx, "disable", "--now", SystemdUnit); err != nil {
		return failed("stop "+SystemdUnit, err, "the unit file "+path+" is left in place; once the service is stopped, delete it by hand")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stopped %s, but could not delete %s (%w); delete it by hand", SystemdUnit, path, err)
	}
	// systemd forgets the deleted unit; nothing depends on it, so a
	// failure here changes nothing.
	_, _ = m.systemctl(ctx, "daemon-reload")
	fmt.Fprintf(m.env.Stdout, "removed %s\n", path)
	return nil
}

func (m *systemdManager) Restart(ctx context.Context) error {
	path := m.path()
	if !exists(path) {
		return ErrNotInstalled
	}
	if ManagedElsewhere(path) && !RunsProgram(m.unitArgv(ctx, path), m.env.Program) {
		return notRunning(SystemdUnit, path, m.env.Program)
	}
	if err := m.restartManaged(ctx, "try-restart", "--no-block"); err != nil {
		return err
	}
	fmt.Fprintf(m.env.Stdout, "restarted %s\n", SystemdUnit)
	return nil
}

func (m *systemdManager) Status(ctx context.Context) control.Service {
	if !m.env.Run.Has("systemctl") {
		return NoneStatus()
	}
	st := control.Service{Manager: Systemd, Unit: SystemdUnit, State: Missing}
	path := m.path()
	switch {
	case !exists(path):
		if _, err := m.systemctl(ctx, "show-environment"); err != nil {
			return NoneStatus() // no user session: nothing can run a unit
		}
	case ManagedElsewhere(path):
		st.State, st.Path = Managed, path
	default:
		st.State, st.Path = Installed, path
	}
	out, err := m.systemctl(ctx, "is-active", SystemdUnit)
	st.Running = err == nil && strings.TrimSpace(out) == "active"
	return st
}
