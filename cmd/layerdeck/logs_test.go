package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/printhook"
)

func TestLogsWithNoDaemonNamesWhereTheLogIs(t *testing.T) {
	isolate(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"logs"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "no Layerdeck daemon is running") || !strings.Contains(errOut.String(), "its log is the file "+printhook.LogPath()) {
		t.Errorf("stderr %q", errOut.String())
	}
	if code := run([]string{"logs", "-n", "0"}, &out, &errOut); code != 2 {
		t.Errorf("-n 0: exit %d", code)
	}
}

// answers is a fake logs.get: each call takes the next answer and records
// the after it was asked with; once they are used up it ends ctx.
type answers struct {
	cancel context.CancelFunc
	list   []answer
	asked  []int
	clock  time.Time
	step   time.Duration // the clock moves this much at each call
}

type answer struct {
	logs control.Logs
	err  error
}

func (a *answers) fetch(_ int, after int) (control.Logs, error) {
	a.asked = append(a.asked, after)
	a.clock = a.clock.Add(a.step)
	if len(a.list) == 0 {
		a.cancel()
		return control.Logs{}, errors.New("done")
	}
	next := a.list[0]
	a.list = a.list[1:]
	return next.logs, next.err
}

func (a *answers) pace(gone time.Duration) followPace {
	return followPace{poll: 0, gone: gone, now: func() time.Time { return a.clock }}
}

func logsOf(run string, last int, lines ...string) answer {
	return answer{logs: control.Logs{Run: run, Last: last, Lines: lines}}
}

// -f prints each new line once, and starts over, saying so, when the
// daemon did: its run id changed, even when its numbers did not go back.
func TestFollowingPrintsEachNewLineOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &answers{cancel: cancel, list: []answer{
		logsOf("A", 3, "c"), logsOf("A", 3), logsOf("A", 5, "d", "e"),
		logsOf("B", 7, "x"), logsOf("B", 7, "b1", "b2", "b3"), // a new run, already past line 5
		logsOf("", 1), logsOf("", 1, "old daemon"), // numbers that went back
	}}
	var out, errOut bytes.Buffer
	if code := followLogs(ctx, a.fetch, control.Logs{Run: "A", Last: 2}, a.pace(time.Minute), &out, &errOut); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	want := "c\nd\ne\n--- the Layerdeck daemon started again (run B); its log from its first line kept:\nb1\nb2\nb3\n" +
		"--- the Layerdeck daemon started again; its log from its first line kept:\nold daemon\n"
	if out.String() != want {
		t.Errorf("printed %q", out.String())
	}
	if !slices.Equal(a.asked, []int{2, 3, 3, 5, 0, 7, 0, 1}) {
		t.Errorf("asked after %v", a.asked)
	}
}

// A failed second ask after a restart is asked again at the next poll:
// -f never stops asking.
func TestFollowingKeepsAskingAfterAFailedStartOver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &answers{cancel: cancel, list: []answer{
		logsOf("B", 1), {err: errors.New("connection reset")},
		logsOf("B", 1), logsOf("B", 1, "first"),
	}}
	var out, errOut bytes.Buffer
	if code := followLogs(ctx, a.fetch, control.Logs{Run: "A", Last: 9}, a.pace(time.Minute), &out, &errOut); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.HasSuffix(out.String(), "first\n") {
		t.Errorf("printed %q", out.String())
	}
}

// While the daemon restarts its socket is gone for a moment: -f waits for
// it, up to its bound, and then says where the log is.
func TestFollowingWaitsForARestartingDaemon(t *testing.T) {
	isolate(t)
	gone := answer{err: control.ErrNoDaemon}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := &answers{cancel: cancel, step: 10 * time.Second, list: []answer{gone, gone, logsOf("B", 1), logsOf("B", 1, "back")}}
	var out, errOut bytes.Buffer
	if code := followLogs(ctx, a.fetch, control.Logs{Run: "A", Last: 4}, a.pace(30*time.Second), &out, &errOut); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "started again (run B)") || !strings.Contains(errOut.String(), "waiting up to 30s for it to start again") {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}

	a = &answers{cancel: cancel, step: 10 * time.Second, list: []answer{gone, gone, gone, gone, gone}}
	errOut.Reset()
	if code := followLogs(context.Background(), a.fetch, control.Logs{Run: "A", Last: 4}, a.pace(30*time.Second), &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "the daemon has not answered for 30s") || !strings.Contains(errOut.String(), printhook.LogPath()) {
		t.Errorf("stderr %q", errOut.String())
	}
}
