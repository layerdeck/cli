package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/link"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/setup"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/version"
)

// initPause is how long init holds a running daemon off a printer it
// probes: a probe takes seconds, and the lease ends by itself after.
const initPause = 120

// runWizard runs init's screen; tests replace it.
var runWizard = setup.Run

// runInit is layerdeck init: the wizard in a terminal, else (or with
// --non-interactive) every step from the flags.
func runInit(args []string, stdout, stderr io.Writer) int {
	// Read and immediately scrub the one-time setup token from the process
	// environment so no child process (service manager, browser, etc.) inherits it.
	linkToken := os.Getenv("LAYERDECK_LINK_TOKEN")
	_ = os.Unsetenv("LAYERDECK_LINK_TOKEN")
	site := os.Getenv("LAYERDECK_SITE")

	o, help, err := setup.ParseArgs(args)
	if help {
		fmt.Fprint(stdout, setup.Usage)
		return 0
	}
	if err != nil {
		usageError(stderr, "layerdeck init: ", err.Error(), setup.Usage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	d := initDeps(stdout, stderr)
	d.LinkToken = linkToken
	d.Server = o.Server
	d.Site = site
	if o.Interactive && interactive(stdout) {
		failed, err := runWizard(d, style.For(stdout, os.Getenv).HasColor(), setup.DefaultWaits)
		switch {
		case err != nil:
			lines(stderr).Error("layerdeck init: ", fmt.Sprintf("the setup screen stopped (%v)", err),
				out.Try("Run it without a screen with", hint.Command("init", "--non-interactive")))
			return 1
		case failed:
			return 1
		}
		return 0
	}
	return setup.Headless(context.Background(), d, o, lines(stdout), setup.DefaultWaits)
}

// initDeps is init's view of this computer: the config, the server, the
// printers, the daemon and the service manager.
func initDeps(stdout, stderr io.Writer) setup.Deps {
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	d := setup.Deps{
		GOOS: runtime.GOOS, Tested: screen.Tested, Version: version.Version,
		Config: config.LoadReadOnly, ReadOnly: config.ReadOnly, Update: config.Update,
		Account: func(ctx context.Context, server, token string) (me.Account, error) {
			a, err := me.Fetch(ctx, client, server, token)
			if err == nil {
				_ = me.Save(server, token, a, time.Now()) // for the status screen; read again when missing
			}
			return a, err
		},
		StartLink: func(ctx context.Context, cfg *config.Config) (config.PendingLink, string, error) {
			// The wizard shows the page and opens the browser itself: the
			// linker only reports it.
			var page string
			l := &link.Linker{Client: client, Stderr: io.Discard, Open: func(u string) bool { page = u; return true }}
			p, err := l.Start(ctx, cfg, false)
			return p, page, err
		},
		Claim: func(ctx context.Context, cfg *config.Config, p config.PendingLink) (string, error) {
			token, err := (&link.Linker{Client: client, Stderr: io.Discard}).ClaimOnce(ctx, cfg, p)
			if token != "" {
				_ = control.Reload(ctx, netx.Dial(), control.Path(), control.CallTimeout) // a daemon uses it at once
			}
			return token, err
		},
		LinkServer: func(_ context.Context, server string) error {
			if code := printhook.Main([]string{"--link", "--server", server}, stdout, stderr); code != 0 {
				return fmt.Errorf("linking to %s did not finish. Its messages above say why", api.Shown(server))
			}
			return nil
		},
		Printers: func(ctx context.Context, server, token string) ([]setup.Remote, error) {
			return setup.FetchPrinters(ctx, client, server, token)
		},
		Discover: discover,
		Pause:    pausePrinter,
		Service:  serviceStatus,
		Daemon: func(ctx context.Context) (control.Status, error) {
			return control.GetStatus(ctx, netx.Dial(), control.Path(), control.CallTimeout)
		},
		Reload: func(ctx context.Context) error {
			return control.Reload(ctx, netx.Dial(), control.Path(), control.CallTimeout)
		},
		Slicers: func() []setup.Slicer { return setup.FindSlicers(runtime.GOOS, home, os.Getenv) },
		Command: hint.Command,
		Argv:    hint.Argv,
		Open:    link.OpenBrowser,
	}
	if p, ok := printerDriver().(setup.Prober); ok {
		d.Prober = p
	}
	if service.For(serviceGOOS, serviceEnv(io.Discard, io.Discard)) != nil {
		d.Install = installService
	}
	return d
}

// installService installs the unit with the wizard's linger choice, and
// returns what the service manager said.
func installService(ctx context.Context, linger bool) (string, error) {
	var out bytes.Buffer
	env := serviceEnv(&out, &out)
	env.Ask = func(string, bool) bool { return linger }
	m := service.For(serviceGOOS, env)
	if m == nil {
		return "", errors.New("no service manager on this computer")
	}
	err := m.Install(ctx, service.InstallOptions{Linger: linger})
	return out.String(), err
}

// pausePrinter asks a running daemon to stop following printer serial
// while init probes it, and returns what ends the pause: printer.resume
// with the lease. With no daemon nothing is asked.
func pausePrinter(ctx context.Context, serial string) (func(), error) {
	lease, err := control.Pause(ctx, netx.Dial(), control.Path(), control.PauseTimeout, serial, initPause, "")
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		return func() {}, nil
	case err != nil && lease == "":
		return func() {}, err
	}
	return func() {
		if rerr := control.Resume(context.Background(), netx.Dial(), control.Path(), control.CallTimeout, serial, lease); rerr != nil &&
			!errors.Is(rerr, control.ErrNoDaemon) {
			logx.Warnf("%s: the daemon was not told to follow the printer again (%v); it does when the pause ends", serial, rerr)
		}
	}, err
}
