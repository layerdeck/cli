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
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/service"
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

// logsPoll is how often logs -f asks for new lines; tests shorten it.
var logsPoll = time.Second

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
		fmt.Fprintf(stderr, "layerdeck logs: %v\n%s", err, logsUsage)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "layerdeck logs: unknown argument %q\n%s", fs.Arg(0), logsUsage)
		return 2
	}
	if *n < 1 || *n > control.MaxLogLines {
		fmt.Fprintf(stderr, "layerdeck logs: -n must be 1 to %d\n", control.MaxLogLines)
		return 2
	}
	fetch := func(count int, after int) ([]string, int, error) {
		return control.GetLogs(ctx, netx.Dial(), control.Path(), control.CallTimeout, count, after)
	}
	lines, last, err := fetch(*n, 0)
	if err != nil {
		if errors.Is(err, control.ErrNoDaemon) {
			fmt.Fprintf(stderr, "no Layerdeck daemon is running, so no recent lines are kept; %s\n", logPlaces())
		} else {
			fmt.Fprintf(stderr, "layerdeck logs: %v; %s\n", err, logPlaces())
		}
		return 1
	}
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	if !*follow {
		return 0
	}
	return followLogs(ctx, fetch, last, logsPoll, stdout, stderr)
}

// followLogs prints each new line until ctx ends, asking every poll. A
// daemon that started again numbers its lines from 1: its lines are
// printed from its first one kept.
func followLogs(ctx context.Context, fetch func(int, int) ([]string, int, error), after int, poll time.Duration, stdout, stderr io.Writer) int {
	t := time.NewTimer(poll)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-t.C:
		}
		lines, last, err := fetch(control.MaxLogLines, after)
		switch {
		case ctx.Err() != nil:
			return 0
		case err != nil:
			fmt.Fprintf(stderr, "layerdeck logs: the daemon stopped answering (%v); %s\n", err, logPlaces())
			return 1
		case last < after:
			lines, last, err = fetch(control.MaxLogLines, 0)
			if err != nil {
				continue
			}
		}
		for _, l := range lines {
			fmt.Fprintln(stdout, l)
		}
		after = last
		t.Reset(poll)
	}
}

// logPlaces names where the daemon's log is, and what its service
// manager keeps of its output.
func logPlaces() string {
	where := "its log is the file " + printhook.LogPath()
	switch serviceGOOS {
	case "linux":
		where += "; what the service printed is in: journalctl --user -u " + service.SystemdUnit
	case "darwin":
		home, err := os.UserHomeDir()
		if err == nil {
			where += "; what the service printed is in " + service.LaunchdLog(service.Env{Home: home})
		}
	}
	return where
}
