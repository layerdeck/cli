package main

import (
	"context"
	"fmt"
	"time"

	launchinfo "github.com/layerdeck/cli/internal/launch"
)

// restartDelay is how long the launcher waits after the daemon exits
// non-zero, or does not start, before it starts it again: the
// RestartSec=60 of the systemd unit and the ThrottleInterval of the
// launchd agent.
const restartDelay = time.Minute

// supervise runs start until it gives exit code 0, then returns 0. Exit
// code launchinfo.RestartExitCode is the daemon that updated its binary: it is
// started again at once, with no wait and nothing logged, unless replaced
// says the update replaced this launcher too: then supervise returns with
// handover set, for the new launcher to take over. After
// a non-zero exit, or a start that fails (err), it waits restartDelay and
// starts it again, with no limit: the task ending ends the launcher and
// the daemon with it. A failure is logged the first time, and again only
// when it changes, so a daemon that cannot start does not fill the log.
// When ctx ends while it waits, it returns the last exit code (1 for a
// failed start).
func supervise(ctx context.Context, start func() (int, error), wait func(context.Context, time.Duration),
	logf func(string, ...any), replaced func() bool) (code int, handover bool) {
	last := ""
	for {
		code, err := start()
		if err == nil && code == 0 {
			return 0, false
		}
		if err == nil && code == launchinfo.RestartExitCode {
			if replaced() {
				return code, true
			}
			continue
		}
		what := fmt.Sprintf("exited with code %d", code)
		if err != nil {
			what, code = err.Error(), 1
		}
		if what != last {
			logf("%s. It starts again in a minute, and again after each failure, while the scheduled task runs", what)
			last = what
		}
		wait(ctx, restartDelay)
		if ctx.Err() != nil {
			return code, false
		}
	}
}

// sleep waits d, or until ctx ends.
func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// relaunchExitCode is what a launcher started by an older launcher
// (nested) exits with when an update replaced it in turn: the older one
// then starts the newest layerdeck-bg.exe, so at most two launchers run,
// however many updates come before the next sign-in.
const relaunchExitCode = 76

// handOver runs the new launcher after an update replaced this one, and
// returns the code to exit with. Task Scheduler follows the process it
// started, and its restart-on-failure does not see an exit code, so this
// launcher cannot just exit for the task to start the new one: it stays,
// as the task's process, and runs the new launcher as its child, in its
// job object, so that ending the task still ends them all. A nested
// launcher instead exits with relaunchExitCode, for the launcher above it
// to start the newest one.
func handOver(nested bool, runNew func() (int, error), logf func(string, ...any)) int {
	if nested {
		return relaunchExitCode
	}
	for {
		code, err := runNew()
		switch {
		case err != nil:
			logf("could not start the updated launcher (%v). Sign out and in again, or restart the computer, to start it", err)
			return 1
		case code != relaunchExitCode:
			return code
		}
	}
}
