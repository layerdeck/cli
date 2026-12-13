// Command layerdeck-bg starts the Layerdeck daemon with no console
// window, for the Windows scheduled task: a console program the task
// started would open a window at every sign-in. It is built as a GUI
// program (-H=windowsgui) and has no output of its own.
//
// It runs layerdeck.exe from its own folder with its own arguments
// (`run --config <file>`), LAYERDECK_SERVICE=1 and CREATE_NO_WINDOW. It
// puts itself and so the daemon in a job object that ends every process
// in it once the launcher is gone, so `schtasks /End`, which ends the
// launcher, ends the daemon too.
//
// Task Scheduler's restart-on-failure tries again only when the task
// fails to launch; it does not see the program's exit code. So the
// launcher waits for the daemon, and when it exits non-zero (a crash), or
// does not start, it waits a minute and starts it again, for as long as
// the task runs. A clean exit (0) ends the launcher. A failure goes to
// layerdeck_print.log.
//
// An update renames layerdeck-bg.exe aside and puts the new one in its
// place, and the daemon exits with launch.RestartExitCode. When the
// launcher's own file was replaced, it starts the new launcher as its
// child (handOver) instead of the daemon, so the new launcher's code runs
// from then on.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
)

func main() {
	os.Exit(launch(context.Background(), executable(), os.Args[1:], os.Environ(), sleep))
}

// nestedEnv marks a launcher started by an older launcher (handOver).
const nestedEnv = "LAYERDECK_BG_NESTED"

// fileChanged reports whether path is no longer the file was: an update
// renamed it aside and put another in its place. A file that could not be
// read at the start never counts as changed.
func fileChanged(path string, was os.FileInfo) bool {
	if was == nil {
		return false
	}
	now, err := os.Stat(path)
	return err == nil && !os.SameFile(was, now)
}

// launcherCommand runs the launcher at self again, as a nested one.
func launcherCommand(self string, args, environ []string) *exec.Cmd {
	cmd := exec.Command(self, args...)
	cmd.Env = append(withoutNested(environ), nestedEnv+"=1")
	cmd.SysProcAttr = hidden()
	return cmd
}

// withoutNested is environ without nestedEnv, which only a launcher reads.
func withoutNested(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		if !strings.HasPrefix(kv, nestedEnv+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// executable is this program's path, symlinks resolved.
func executable() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		return real
	}
	return exe
}

// daemonName is the program the launcher starts, in its own folder.
func daemonName() string {
	if runtime.GOOS == "windows" {
		return "layerdeck.exe"
	}
	return "layerdeck"
}

// logPath is $LAYERDECK_LOG, else layerdeck_print.log next to the
// launcher: the log layerdeck itself writes (printhook.LogPath).
func logPath(self string) string {
	if p := os.Getenv("LAYERDECK_LOG"); p != "" {
		return p
	}
	return filepath.Join(filepath.Dir(self), "layerdeck_print.log")
}

// command is the daemon's command: the program next to self, the
// launcher's arguments, its environment with LAYERDECK_SERVICE=1.
func command(self string, args, environ []string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(filepath.Dir(self), daemonName()), args...)
	cmd.Env = append(withoutNested(environ), "LAYERDECK_SERVICE=1")
	cmd.SysProcAttr = hidden()
	return cmd
}

// launch runs the daemon, again after each failure, and returns the exit
// code to leave with. wait is how it waits between two starts.
func launch(ctx context.Context, self string, args, environ []string, wait func(context.Context, time.Duration)) int {
	daemon := command(self, args, environ).Path
	reinstall := installCommand(daemon, args)
	logged := false
	logf := func(format string, a ...any) {
		if !logged {
			logx.Setup(logPath(self))
			logged = true
		}
		logx.Errorf("layerdeck-bg: %s: "+format, append([]any{daemon}, a...)...)
	}
	defer func() {
		if logged {
			logx.Close()
		}
	}()
	// Before the daemon starts, so it is in the job from its first
	// instruction.
	if err := killWithMe(); err != nil {
		logf("could not set up the job object (%v), so the daemon would outlive the task; it is not started; install the service again with: %s", err, reinstall)
		return 1
	}
	start := func() (int, error) {
		code, err := runOnce(command(self, args, environ))
		if err != nil {
			err = fmt.Errorf("%w; check that it is there and runs, or install the service again with: %s", err, reinstall)
		}
		return code, err
	}
	was, _ := os.Stat(self) // nil when it cannot be read: never replaced
	code, handover := supervise(ctx, start, wait, logf, func() bool { return fileChanged(self, was) })
	if !handover {
		return code
	}
	nested := slices.Contains(environ, nestedEnv+"=1")
	return handOver(nested, func() (int, error) { return runOnce(launcherCommand(self, args, environ)) }, logf)
}

// installCommand is `service install` for the daemon, with the --config
// the launcher passes it.
func installCommand(daemon string, args []string) string {
	defer hint.SetProgram(daemon)()
	if i := slices.Index(args, "--config"); i >= 0 && i+1 < len(args) {
		defer hint.SetConfig(args[i+1])()
	}
	return hint.Command("service", "install")
}

// runOnce starts cmd and waits for it: its exit code, or why it did not
// start or was lost.
func runOnce(cmd *exec.Cmd) (int, error) {
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("could not start it: %w", err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0, nil
	case errors.As(err, &exit):
		return exit.ExitCode(), nil
	}
	return 0, fmt.Errorf("lost it: %w", err)
}
