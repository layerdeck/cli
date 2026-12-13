// Command layerdeck-bg starts the Layerdeck daemon with no console
// window, for the Windows scheduled task: a console program the task
// started would open a window at every sign-in. It is built as a GUI
// program (-H=windowsgui) and has no output of its own.
//
// It runs layerdeck.exe from its own folder with its own arguments
// (`run --config <file>`), LAYERDECK_SERVICE=1 and CREATE_NO_WINDOW. It
// puts itself and so the daemon in a job object that ends every process
// in it once the launcher is gone, so `schtasks /End`, which ends the
// launcher, ends the daemon too. It waits for the daemon and exits with
// its exit code, so the task's restart-on-failure sees a crash. A failure
// to start the daemon goes to layerdeck_print.log.
package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"github.com/layerdeck/cli/internal/logx"
)

func main() {
	os.Exit(launch(executable(), os.Args[1:], os.Environ()))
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
	cmd.Env = append(append([]string{}, environ...), "LAYERDECK_SERVICE=1")
	cmd.SysProcAttr = hidden()
	return cmd
}

// launch runs the daemon and returns the exit code to leave with.
func launch(self string, args, environ []string) int {
	cmd := command(self, args, environ)
	fail := func(what string, err error) int {
		logx.Setup(logPath(self))
		defer logx.Close()
		logx.Errorf("layerdeck-bg: %s %s: %v; the scheduled task tries again in a minute; check that %s is there and runs, or install the service again",
			what, cmd.Path, err, cmd.Path)
		return 1
	}
	// Before the daemon starts, so it is in the job from its first
	// instruction.
	if err := killWithMe(); err != nil {
		return fail("could not set up the job object for", err)
	}
	if err := cmd.Start(); err != nil {
		return fail("could not start", err)
	}
	err := cmd.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	}
	return fail("lost", err)
}
