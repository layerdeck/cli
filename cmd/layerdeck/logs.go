package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/style"
)

const logsUsage = `usage: layerdeck logs [-n N] [-f]

Prints the running daemon's recent log lines: it keeps the last 1000 in
memory. With no daemon running, says where its log is: the file
layerdeck_print.log beside the binary (or $LAYERDECK_LOG), and where the
service manager keeps what it printed. A log line never holds a token or
an access code.

  -n N   the last N lines (default 50, at most 1000)
  -f     then keep printing new lines until Ctrl-C
`

// logsPoll is how often logs -f asks for new lines, and logsGone how
// long it waits for a daemon that does not answer, as while it restarts.
var (
	logsPoll = time.Second
	logsGone = 30 * time.Second
)

// runLogs is layerdeck logs.
func runLogs(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runLogsUntil(ctx, args, stdout, stderr)
}

func runLogsUntil(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("layerdeck logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	n := fs.Int("n", 50, "")
	follow := fs.Bool("f", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, logsUsage)
			return 0
		}
		usageError(stderr, "layerdeck logs: ", err.Error(), logsUsage)
		return 2
	}
	if fs.NArg() > 0 {
		usageError(stderr, "layerdeck logs: ", fmt.Sprintf("unknown argument %q", fs.Arg(0)), logsUsage)
		return 2
	}
	if *n < 1 || *n > control.MaxLogLines {
		lines(stderr).Error("layerdeck logs: ", fmt.Sprintf("-n must be 1 to %d", control.MaxLogLines), out.Fix{})
		return 2
	}
	fetch := func(count int, after int) (control.Logs, error) {
		return control.GetLogs(ctx, netx.Dial(), control.Path(), control.CallTimeout, count, after)
	}
	got, err := fetch(*n, 0)
	if err != nil {
		e := lines(stderr)
		if errors.Is(err, control.ErrNoDaemon) {
			e.Line(style.Info, "No Layerdeck daemon is running, so no recent lines are kept",
				"no Layerdeck daemon is running, so no recent lines are kept. "+logPlaces())
			if e.IsStyled() {
				e.Hint(logPlaces())
			}
		} else {
			e.ErrorNote("layerdeck logs: ", err.Error(), logPlaces())
		}
		return 1
	}
	for _, l := range got.Lines {
		fmt.Fprintln(stdout, l)
	}
	if !*follow {
		return 0
	}
	return followLogs(ctx, fetch, got, followPace{poll: logsPoll, gone: logsGone, now: time.Now}, stdout, stderr)
}

// followPace is how logs -f asks: every poll, and while the daemon does not
// answer, for at most gone by the clock now.
type followPace struct {
	poll, gone time.Duration
	now        func() time.Time
}

// followLogs prints each new line after seen, the answer printed last,
// until ctx ends, asking every poll. A daemon that started again (another
// run id, or numbers that went back) numbers its lines from 1: a line
// says so, and its lines are printed from its first one kept. While the
// daemon does not answer, as while it restarts, it asks again for up to
// gone, then says where the log is and returns 1.
func followLogs(ctx context.Context, fetch func(int, int) (control.Logs, error), seen control.Logs, f followPace, stdout, stderr io.Writer) int {
	o, e := lines(stdout), lines(stderr)
	after, run := seen.Last, seen.Run
	t := time.NewTimer(f.poll)
	defer t.Stop()
	var lost time.Time // when the daemon stopped answering; zero while it answers
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-t.C:
			t.Reset(f.poll)
		}
		got, err := fetch(control.MaxLogLines, after)
		if err == nil && (got.Run != run || got.Last < after) {
			got, err = fetch(control.MaxLogLines, 0)
			if err == nil {
				which := ""
				if got.Run != "" {
					which = " (run " + got.Run + ")"
				}
				o.Line(style.Info, "The Layerdeck daemon started again"+which+". Its log from its first line kept:",
					"--- the Layerdeck daemon started again"+which+". Its log from its first line kept:")
			}
		}
		switch {
		case ctx.Err() != nil:
			return 0
		case err != nil && lost.IsZero():
			lost = f.now()
			e.Line(style.Warn, fmt.Sprintf("The daemon does not answer (%v). Waiting up to %s for it to start again", err, f.gone),
				fmt.Sprintf("layerdeck logs: the daemon does not answer (%v). Waiting up to %s for it to start again", err, f.gone))
			continue
		case err != nil && f.now().Sub(lost) >= f.gone:
			e.ErrorNote("layerdeck logs: ", fmt.Sprintf("the daemon has not answered for %s (%v)", f.gone, err), logPlaces())
			return 1
		case err != nil:
			continue
		}
		lost = time.Time{}
		for _, l := range got.Lines {
			fmt.Fprintln(stdout, l)
		}
		after, run = got.Last, got.Run
	}
}

// logPlaces names where the daemon's log is, and what its service
// manager keeps of its output.
func logPlaces() string {
	where := "Its log is the file " + printhook.LogPath()
	switch serviceGOOS {
	case "linux":
		where += ". What the service printed is in: journalctl --user -u " + service.SystemdUnit
	case "darwin":
		home, err := os.UserHomeDir()
		if err == nil {
			where += ". What the service printed is in " + service.LaunchdLog(service.Env{Home: home})
		}
	}
	return where
}
