package main

import (
	"context"
	"testing"
	"time"

	launchinfo "github.com/layerdeck/cli/internal/launch"
)

// A daemon that updated its binary exits with launchinfo.RestartExitCode: the
// launcher starts the new one at once, waits for nothing and logs nothing.
func TestSuperviseStartsAnUpdatedDaemonAgainAtOnce(t *testing.T) {
	codes := []int{launchinfo.RestartExitCode, 0}
	starts := 0
	start := func() (int, error) {
		code := codes[starts]
		starts++
		return code, nil
	}
	waited, logged := 0, 0
	got := supervise(context.Background(), start,
		func(context.Context, time.Duration) { waited++ },
		func(string, ...any) { logged++ })
	if got != 0 || starts != 2 || waited != 0 || logged != 0 {
		t.Errorf("exit %d after %d starts, %d waits, %d log lines; want 0 after 2, none", got, starts, waited, logged)
	}
}
