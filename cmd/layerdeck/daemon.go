package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/doctor"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/version"
)

const runUsage = `usage: layerdeck run

Runs the Layerdeck daemon in the foreground until it is stopped (Ctrl-C,
or the service manager). It answers the website's Test button, sends saved
items, and serves the control socket that status, doctor and the slicer
hook talk to. One runs per computer: a second one stops at once.
`

const statusUsage = `usage: layerdeck status [--json]

What the daemon does and what is wrong, each with its fix. With no daemon
running, what the config and the outbox say. --json prints the same for
scripts and health checks; a token shows only as "set" or "not set".
Exit 0 when nothing is wrong, 1 when a problem is listed.
`

const doctorUsage = `usage: layerdeck doctor [--offline]

Checks the config, the folders, the link, the server, the token (with the
server, unless --offline), the daemon and the outbox. Changes nothing.
Exit 1 when a check fails.
`

// runDaemonCommand is layerdeck run until an interrupt or SIGTERM (what
// systemd and launchd send; Task Scheduler ends the process).
func runDaemonCommand(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDaemon(ctx, args, stderr)
}

// runDaemon is layerdeck run until ctx ends.
func runDaemon(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(stderr, runUsage)
			return 0
		}
		fmt.Fprintf(stderr, "layerdeck run: unknown argument %q\n%s", args[0], runUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	var d *daemon.Daemon
	d = daemon.New(daemon.Options{
		Client: client, Store: printhook.OpenStore(client), Script: printhook.ScriptName,
		Version: version.Version, Stderr: stderr, Socket: control.Path(), Watchers: daemon.NoWatchers{},
		OnReady: func() {
			fmt.Fprintf(stderr, "%s %s daemon running (run %s); Ctrl-C to stop\n", printhook.ScriptName, version.Version, d.RunID())
		},
	})
	err := d.Run(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, control.ErrAlreadyRunning):
		fmt.Fprintf(stderr, "layerdeck run: %v; see it with: %s\n", err, hint.Command("status"))
		return 1
	}
	logx.Errorf("the daemon stopped: %v", err)
	fmt.Fprintf(stderr, "layerdeck run: %v; start it again\n", err)
	return 1
}

// runStatus is layerdeck status [--json].
func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		case "-h", "--help":
			fmt.Fprint(stdout, statusUsage)
			return 0
		default:
			fmt.Fprintf(stderr, "layerdeck status: unknown argument %q\n%s", a, statusUsage)
			return 2
		}
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	st := status.Collect(ctx, status.Options{Dial: netx.Dial(), Socket: control.Path(),
		Store: printhook.OpenStore(client), Version: version.Version})
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			fmt.Fprintf(stderr, "layerdeck status: %v\n", err)
			return 1
		}
	} else {
		fmt.Fprint(stdout, status.Text(st))
	}
	if len(st.Problems) > 0 {
		return 1
	}
	return 0
}

// runDoctor is layerdeck doctor [--offline].
func runDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	offline := false
	for _, a := range args {
		switch a {
		case "--offline":
			offline = true
		case "-h", "--help":
			fmt.Fprint(stdout, doctorUsage)
			return 0
		default:
			fmt.Fprintf(stderr, "layerdeck doctor: unknown argument %q\n%s", a, doctorUsage)
			return 2
		}
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	checks := doctor.Run(ctx, doctor.Options{Client: client, Dial: netx.Dial(), Socket: control.Path(),
		Store: printhook.OpenStore(client), Offline: offline})
	return doctor.Print(stdout, checks)
}
