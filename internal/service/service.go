// Package service runs `layerdeck run` in the background as the person's
// own user, never root: a systemd user unit on Linux, a launchd agent on
// macOS, a Task Scheduler task on Windows (the service section of
// layerdeck_ams.py 1.6.12). There is one unit per computer.
//
// Every command a Manager runs goes through a Runner. Tests hand it a fake
// one (servicetest.Fake); the real one, Exec, refuses to run inside a test
// binary, so a test can never start, stop or remove a real service.
//
// A unit file Layerdeck did not write, a symlink (home-manager and
// nix-darwin link into /nix/store), a file this user cannot write, or a
// file in a system-wide folder (/etc/systemd/user, /Library/LaunchAgents),
// is managed elsewhere: it is never replaced, overridden or deleted.
//
// The unit is this user's, so install, uninstall and restart refuse to
// run as root: root may write any file, a managed one too.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
)

// Description names the unit in each service manager.
const Description = "Layerdeck daemon (event stream, outbox and printers)"

// The managers' names, as control.Service.Manager shows them.
const (
	Systemd       = "systemd"
	Launchd       = "launchd"
	TaskScheduler = "task scheduler"
	None          = "none"
)

// The unit's state, as control.Service.State shows it.
const (
	Installed = "installed" // a file Layerdeck wrote
	Managed   = "managed"   // a file managed elsewhere (see the package doc)
	Missing   = "missing"
)

// CommandTimeout bounds each command a Manager runs.
const CommandTimeout = time.Minute

// ErrNotInstalled is returned by Restart when there is no unit.
var ErrNotInstalled = errors.New("no Layerdeck service is installed")

// ErrInTest is what Exec returns inside a test binary.
var ErrInTest = errors.New("service: a test may not run a real service command")

// Runner runs a service manager's commands.
type Runner interface {
	// Run runs argv and returns its standard output. A command that
	// exits non-zero gives an *ExitError; one that cannot start gives the
	// os/exec error (errors.Is(err, exec.ErrNotFound) when the tool is
	// missing).
	Run(ctx context.Context, argv ...string) (string, error)
	// Has reports whether the tool is on this computer.
	Has(tool string) bool
}

// ExitError is a command that ran and exited non-zero.
type ExitError struct {
	Argv   []string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("`%s` exited %d", hint.JoinPOSIX(e.Argv), e.Code)
	if e.Stderr != "" {
		msg += " (" + e.Stderr + ")"
	}
	return msg
}

// Exec is the real Runner.
type Exec struct{}

// Run runs argv with CommandTimeout, its output captured.
func (Exec) Run(ctx context.Context, argv ...string) (string, error) {
	if testing.Testing() {
		return "", ErrInTest
	}
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return stdout.String(), &ExitError{Argv: argv, Code: exit.ExitCode(), Stderr: firstLines(stderr.String())}
	}
	return stdout.String(), err
}

// Has is exec.LookPath; inside a test binary nothing is found.
func (Exec) Has(tool string) bool {
	if testing.Testing() {
		return false
	}
	_, err := exec.LookPath(tool)
	return err == nil
}

// firstLines is a command's error output for a message: its first three
// lines, trimmed, joined with ", ".
func firstLines(s string) string {
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(s), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
		if len(out) == 3 {
			break
		}
	}
	return strings.Join(out, ", ")
}

// Env is everything a Manager reads about this computer and this run.
type Env struct {
	Run     Runner
	Home    string              // the home folder
	Program string              // this binary, absolute, symlinks resolved
	Config  string              // the config the unit names, absolute
	Getenv  func(string) string // XDG_STATE_HOME, XDG_DATA_HOME, LOCALAPPDATA, USERDOMAIN, USERNAME
	UID     int                 // launchd's gui/<uid> domain
	User    string              // the login name, for loginctl
	Version string              // this binary's version, for a download hint
	Stdout  io.Writer           // what was done
	Stderr  io.Writer           // warnings
	// Out and Err write to Stdout and Stderr with marks and colour in a
	// terminal (package out); nil writes the plain lines.
	Out, Err *out.Out
	// Ask asks a yes/no question with its default; nil without a
	// terminal.
	Ask   func(question string, yes bool) bool
	Sleep func(time.Duration)
	// Root is the folder the system-wide unit folders are under (/etc,
	// /usr/lib, /Library): "" is /. Tests set a temporary folder, so
	// they never read this computer's own.
	Root string
	// DaemonRuns reports whether a daemon holds this computer's control
	// socket. Task Scheduler gives a task's state only in the language
	// of Windows, so a task's Running is this; nil is false.
	DaemonRuns func(context.Context) bool
}

// say is a result line of level on Stdout.
func (e Env) say(l style.Level, text string) {
	o := e.Out
	if o == nil {
		o = out.Plain(e.Stdout)
	}
	o.Line(l, text, text)
}

// warn is a warning on Stderr.
func (e Env) warn(text string) {
	o := e.Err
	if o == nil {
		o = out.Plain(e.Stderr)
	}
	o.Warn(text)
}

// Argv is what the unit runs: this binary's daemon with this config.
func (e Env) Argv() []string { return []string{e.Program, "run", "--config", e.Config} }

// InstallOptions are service install's flags.
type InstallOptions struct {
	Linger  bool // systemd: turn lingering on without asking
	NoStart bool // register it for the next login, but do not start it now
}

// Manager installs, removes, restarts and reports the one unit.
type Manager interface {
	Name() string
	Unit() string
	// Install writes and registers the unit, and starts it unless
	// o.NoStart. A unit managed elsewhere is left as it is.
	Install(ctx context.Context, o InstallOptions) error
	// Uninstall stops and removes the unit. No unit is no error.
	Uninstall(ctx context.Context) error
	// Restart restarts the unit; ErrNotInstalled when there is none.
	Restart(ctx context.Context) error
	Status(ctx context.Context) control.Service
}

// For is the Manager of goos, or nil where there is none.
func For(goos string, env Env) Manager {
	switch goos {
	case "linux":
		return &systemdManager{env}
	case "darwin":
		return &launchdManager{env}
	case "windows":
		return &taskManager{env}
	}
	return nil
}

// NoneStatus is the status where no service manager can run the daemon.
func NoneStatus() control.Service { return control.Service{Manager: None, State: Missing} }

// ManagedElsewhere is managed_outside: a unit file Layerdeck did not
// write and must not replace or delete. Layerdeck writes only regular
// files it can write again.
func ManagedElsewhere(path string) bool {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false
	case err != nil:
		return true
	case fi.Mode()&fs.ModeSymlink != 0:
		return true
	}
	return writable(path) != nil
}

// RunsProgram is runs_program: one of argv is program, by its path or
// once symlinks are resolved on both sides.
func RunsProgram(argv []string, program string) bool {
	want := resolved(program)
	for _, arg := range argv {
		if arg == program || (filepath.IsAbs(arg) && resolved(arg) == want) {
			return true
		}
	}
	return false
}

func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}
