package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/doctor"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/slicercache"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
	"github.com/layerdeck/cli/internal/watcher"
)

const runUsage = `usage: layerdeck run

Runs the Layerdeck daemon in the foreground until it is stopped (Ctrl-C,
or the service manager). It answers the website's Test button, sends saved
items, follows each printer of the account listed in the config (its jobs,
their progress, and what its slots hold), and serves the control socket
that status, doctor and the slicer hook talk to. Every 5 minutes it
rereads the account's printers and writes them into the config. With
"auto_update": true in the config it looks for a newer release at most
every 6 hours, installs it once no print event waits in memory and the
outbox is not sending, and starts again with it. One runs per computer: a
second one stops at once.
`

const statusUsage = `usage: layerdeck status [--json]

What the daemon does and what is wrong, each with its fix. With no daemon
running, what the config and the outbox say. Updates says the newest
release of each channel, from the website's signed manifests, asked again
when the last look is 5 minutes old. --json prints the same for scripts
and health checks. A token shows only as "set" or "not set".
Exit 0 when nothing is wrong, 1 when a problem is listed.
`

const doctorUsage = `usage: layerdeck doctor [--offline]

Checks the config, the folders, the link, the server, the token (with the
server, unless --offline), the daemon, the outbox, and the newest release
of each channel (from the website, unless --offline: then the last look).
Changes nothing.
Exit 1 when a check fails.
`

// runDaemonCommand is layerdeck run until an interrupt or SIGTERM (what
// systemd and launchd send; Task Scheduler ends the process).
func runDaemonCommand(args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runDaemon(ctx, args, stderr)
}

// printerDriver is the driver the daemon's watchers follow printers with;
// tests point it at a fake printer.
var printerDriver = func() driver.Driver { return &bambu.Driver{} }

// runDaemon is layerdeck run until ctx ends.
func runDaemon(ctx context.Context, args []string, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(stderr, runUsage)
			return 0
		}
		usageError(stderr, "layerdeck run: ", fmt.Sprintf("unknown argument %q", args[0]), runUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	e := lines(stderr)
	logx.KeepRecent(control.MaxLogLines) // for layerdeck logs
	defer logx.KeepRecent(0)
	update.RemoveOld(hint.Program())
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	store := printhook.OpenStore(client)
	socket := control.Path()
	started := false // set once, before Run returns, on Run's goroutine
	// The watchers start only once d.Run runs, so d is set before they
	// read the settings or wake the outbox. Settings is the daemon's own:
	// it gives no token while the server refuses it, as the outbox loop
	// sees it, and it is safe to call from every watcher at once.
	var d *daemon.Daemon
	auto := &update.Auto{Current: version.Version, Source: updateSource,
		Installer: update.Installer{Exe: hint.Program(), GOOS: updateGOOS, GOARCH: updateGOARCH, Aside: updateAside}}
	watchers := &watcher.Set{Driver: printerDriver(), Deps: watcher.Deps{
		Client: client, Store: store,
		Settings: func() (string, string) { return d.Settings() },
		Wake:     func() { d.Poke() },
		Host:     api.HostLabel(), Instance: watcher.NewInstance(),
		Heard: watcher.NewAnnouncements(), Book: addrbook.Open(addrbook.Path()),
		Record:       recordJob,
		LocalPreview: slicercache.Default().Preview,
	}}
	d = daemon.New(daemon.Options{
		Client: client, Store: store, Script: printhook.ScriptName,
		Version: version.Version, Stderr: stderr, Socket: socket, Watchers: watchers, Executable: hint.Program(),
		Account: func(ctx context.Context, server, token string) ([]account.Remote, error) {
			return account.Fetch(ctx, client, server, token)
		},
		Update:  auto.Run,
		Remote:  auto.InstallNow,
		Service: serviceStatus,
		OnReady: func() {
			started = true
			e.Info(fmt.Sprintf("%s %s daemon running (run %s). Ctrl-C to stop", printhook.ScriptName, version.Version, d.RunID()))
		},
	})
	err := d.Run(ctx)
	switch {
	case err == nil:
		return 0
	case errors.Is(err, daemon.ErrRestart):
		return restartDaemon(os.Args, os.Environ(), stderr)
	case errors.Is(err, control.ErrAlreadyRunning):
		e.Error("layerdeck run: ", err.Error(), out.Try("See it with", hint.Command("status")))
		return 1
	}
	msg := runFailure(err, socket, started)
	if started {
		logx.Errorf("the daemon stopped: %s", msg)
	} else {
		logx.Errorf("the daemon did not start: %s", msg)
	}
	e.Error("layerdeck run: ", msg, out.Fix{})
	return 1
}

// recordJob adds a job a printer ended to the local history, unless it
// belongs to an account this computer left meanwhile (an unlink or a
// server change cleared the history). A history that cannot be written
// is logged and the job goes on to the server.
func recordJob(e history.Entry) {
	err := history.AppendIf(e, printhook.HistoryCurrent(e.Server, true))
	switch {
	case errors.Is(err, history.ErrOtherAccount):
		logx.Infof("%s is not added to the local history: this computer is no longer linked to %s", e.Title, api.Shown(e.Server))
	case err != nil:
		logx.Warnf("the local history %s could not be written (%v); the status screen will not list %s; check that this user can write that folder",
			history.Path(), err, e.Title)
	}
}

// runFailure is what a person reads when layerdeck run fails: a control
// socket error that already names its fix as it is, a raw one with a fix
// for the socket's folder, and a socket lost after the start with the
// command that starts the daemon again.
func runFailure(err error, socket string, started bool) string {
	var fixed *control.FixedError
	var unsafe *fsx.UnsafeDirError
	switch {
	case errors.As(err, &fixed), errors.As(err, &unsafe):
		return err.Error()
	case started:
		return fmt.Sprintf("%v. Start it again with: %s", err, hint.Command("run"))
	case runtime.GOOS == "windows":
		return fmt.Sprintf("cannot serve the control pipe %s (%v). Sign in as the user the slicer runs as, then start it again with: %s",
			socket, err, hint.Command("run"))
	}
	return fmt.Sprintf("cannot serve the control socket %s (%v). Make %s a folder this user owns and can write, or set XDG_RUNTIME_DIR to one, then start it again with: %s",
		socket, err, filepath.Dir(socket), hint.Command("run"))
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
			usageError(stderr, "layerdeck status: ", fmt.Sprintf("unknown argument %q", a), statusUsage)
			return 2
		}
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	looks, cfg, looked := lookReleases(ctx, false, true)
	st := status.Collect(ctx, status.Options{Dial: netx.Dial(), Socket: control.Path(),
		Store: printhook.ReadStore(client), Version: version.Version, Exe: hint.Program(), Service: serviceStatus, Log: printhook.LogPath()})
	if looked {
		st.Update = update.Shown(st.Update, cfg, looks)
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			lines(stderr).Error("layerdeck status: ", err.Error(), out.Fix{})
			return 1
		}
	} else {
		if s := style.For(stdout, os.Getenv); s.IsTerminal() {
			fmt.Fprint(stdout, status.Pretty(st, time.Now(), s))
		} else {
			fmt.Fprint(stdout, status.Text(st))
		}
	}
	if len(st.Problems) > 0 {
		return 1
	}
	return 0
}

// lookLimit bounds a look at the channels from status or doctor: a
// website that does not answer must not hold the report long.
const lookLimit = 8 * time.Second

// lookReleases asks the website for each channel's newest release
// (update.Look): always with force, else only when the last look is
// update.LookFor old. With keep it saves what it found, into a state
// folder that exists. ok is false when the config cannot be read: its own
// problem says why, and nothing was asked.
func lookReleases(ctx context.Context, force, keep bool) (l update.Looks, cfg config.Config, ok bool) {
	return lookReleasesWithin(ctx, lookLimit, force, keep)
}

// lookReleasesWithin is lookReleases with its own bound on the look.
func lookReleasesWithin(ctx context.Context, limit time.Duration, force, keep bool) (l update.Looks, cfg config.Config, ok bool) {
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return update.Looks{}, cfg, false
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	asked := true
	if force {
		l = update.Look(ctx, cfg, updateSource, timeNow)
	} else {
		l, asked = update.LookIfDue(ctx, cfg, updateSource, timeNow)
	}
	if asked && keep {
		if err := update.Keep(l); err != nil {
			logx.Warnf("could not save %s (%v)", update.LooksPath(), err)
		}
	}
	return l, cfg, true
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
			usageError(stderr, "layerdeck doctor: ", fmt.Sprintf("unknown argument %q", a), doctorUsage)
			return 2
		}
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	var looks *update.Looks
	if !offline {
		// Doctor changes nothing: what it finds is shown, not saved.
		if l, _, ok := lookReleases(ctx, true, false); ok {
			looks = &l
		}
	}
	checks := doctor.Run(ctx, doctor.Options{Client: client, Dial: netx.Dial(), Socket: control.Path(),
		Store: printhook.ReadStore(client), Offline: offline, Service: serviceStatus, Log: printhook.LogPath(),
		Version: version.Version, Exe: hint.Program(), Releases: looks})
	return doctor.PrintStyled(stdout, checks, style.For(stdout, os.Getenv))
}
