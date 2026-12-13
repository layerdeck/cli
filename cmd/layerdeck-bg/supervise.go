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
// started again at once, with no wait and nothing logged. After
// a non-zero exit, or a start that fails (err), it waits restartDelay and
// starts it again, with no limit: the task ending ends the launcher and
// the daemon with it. A failure is logged the first time, and again only
// when it changes, so a daemon that cannot start does not fill the log.
// When ctx ends while it waits, it returns the last exit code (1 for a
// failed start).
func supervise(ctx context.Context, start func() (int, error), wait func(context.Context, time.Duration), logf func(string, ...any)) int {
	last := ""
	for {
		code, err := start()
		if err == nil && code == 0 {
			return 0
		}
		if err == nil && code == launchinfo.RestartExitCode {
			continue
		}
		what := fmt.Sprintf("exited with code %d", code)
		if err != nil {
			what, code = err.Error(), 1
		}
		if what != last {
			logf("%s; it starts again in a minute, and again after each failure, while the scheduled task runs", what)
			last = what
		}
		wait(ctx, restartDelay)
		if ctx.Err() != nil {
			return code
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
