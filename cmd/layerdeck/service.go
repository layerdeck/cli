package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/version"
)

const serviceUsage = `usage: layerdeck service install [--linger] [--no-start]
       layerdeck service uninstall
       layerdeck service restart

Runs the daemon (layerdeck run) in the background as your own user, never
as root: a systemd user unit on Linux (layerdeck.service), a launchd agent
on macOS (app.layerdeck.layerdeck), a scheduled task on Windows
(Layerdeck, started through layerdeck-bg.exe beside layerdeck.exe). The
unit runs this binary with this config, given as --config.

install     write the unit and start it, replacing the one installed before.
            A unit managed elsewhere (a link into /nix/store from
            home-manager or nix-darwin, a file you cannot write, or one in
            a system-wide folder such as /etc/systemd/user or
            /Library/LaunchAgents) is left as it is: install shows what to
            put in it, and restarts it when it runs this binary.
  --linger    Linux: keep it running while you are logged out
              (loginctl enable-linger), without asking
  --no-start  start it at the next login only
uninstall   stop it and remove its unit.
restart     restart it, after an update or a change to its unit. Start it
            when it is stopped or has failed.
`

// The service manager, the commands it runs, the folder the system-wide
// unit folders are under, and the user id; tests replace them.
var (
	serviceGOOS                  = runtime.GOOS
	serviceRunner service.Runner = service.Exec{}
	serviceRoot                  = ""
	serviceUID                   = os.Getuid
)

// serviceEnv is this computer as a service.Manager sees it.
func serviceEnv(stdout, stderr io.Writer) service.Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	env := service.Env{
		Run: serviceRunner, Home: home, Program: hint.Program(), Config: problem.ConfigFile(),
		Getenv: os.Getenv, UID: serviceUID(), User: loginName(), Version: version.Version,
		Stdout: stdout, Stderr: stderr, Out: lines(stdout), Err: lines(stderr), Root: serviceRoot, DaemonRuns: daemonRuns,
	}
	if launch.IsTerminal(os.Stdin) {
		env.Ask = askYesNo(bufio.NewReader(os.Stdin), stdout)
	}
	return env
}

// daemonRuns is whether a daemon holds this computer's control socket:
// one that answers, or one that holds it and does not answer in time.
func daemonRuns(ctx context.Context) bool {
	_, err := control.GetStatus(ctx, netx.Dial(), control.Path(), control.CallTimeout)
	return !errors.Is(err, control.ErrNoDaemon)
}

// loginName is getpass.getuser(): the login name from the environment,
// else from the user database.
func loginName() string {
	for _, name := range []string{"LOGNAME", "USER", "LNAME", "USERNAME"} {
		if v := os.Getenv(name); v != "" {
			return v
		}
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

// askYesNo is ask_yes_no: an empty answer is the default.
func askYesNo(in *bufio.Reader, out io.Writer) func(string, bool) bool {
	return func(question string, yes bool) bool {
		choices := "y/N"
		if yes {
			choices = "Y/n"
		}
		fmt.Fprintf(out, "%s [%s] ", question, choices)
		line, err := in.ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if answer == "" {
			return yes && (err == nil || line != "")
		}
		return answer == "y" || answer == "yes"
	}
}

// serviceManager is this computer's service manager, or nil.
func serviceManager(stdout, stderr io.Writer) service.Manager {
	return service.For(serviceGOOS, serviceEnv(stdout, stderr))
}

// serviceStatusTimeout bounds the service manager's answer for status
// and doctor.
const serviceStatusTimeout = 5 * time.Second

// serviceStatus is the service as this computer's manager reports it.
func serviceStatus(ctx context.Context) control.Service {
	m := service.For(serviceGOOS, serviceEnv(io.Discard, io.Discard))
	if m == nil {
		return service.NoneStatus()
	}
	ctx, cancel := context.WithTimeout(ctx, serviceStatusTimeout)
	defer cancel()
	return m.Status(ctx)
}

// runService is layerdeck service install|uninstall|restart.
func runService(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, serviceUsage)
		return 2
	}
	action, opts := args[0], service.InstallOptions{}
	if action == "-h" || action == "--help" {
		fmt.Fprint(stdout, serviceUsage)
		return 0
	}
	for _, a := range args[1:] {
		switch {
		case a == "-h" || a == "--help":
			fmt.Fprint(stdout, serviceUsage)
			return 0
		case action == "install" && a == "--linger":
			opts.Linger = true
		case action == "install" && a == "--no-start":
			opts.NoStart = true
		default:
			usageError(stderr, "layerdeck service "+action+": ", fmt.Sprintf("unknown argument %q", a), serviceUsage)
			return 2
		}
	}
	if action != "install" && action != "uninstall" && action != "restart" {
		usageError(stderr, "layerdeck service: ", fmt.Sprintf("unknown action %q", action), serviceUsage)
		return 2
	}
	o, e := lines(stdout), lines(stderr)
	m := serviceManager(stdout, stderr)
	if m == nil {
		e.Error("layerdeck service: ", "no background service on "+serviceGOOS,
			out.Try("Run the daemon under your own supervisor with", hint.Command("run")))
		return 2
	}
	var err error
	switch action {
	case "install":
		warnBeforeInstall(e)
		if err = m.Install(ctx, opts); err == nil && !opts.NoStart {
			o.Hint("see what it does with: " + hint.Command("status"))
		}
	case "uninstall":
		err = m.Uninstall(ctx)
	case "restart":
		err = m.Restart(ctx)
		if errors.Is(err, service.ErrNotInstalled) {
			e.Error("layerdeck service restart: ", err.Error(), out.Try("Install it with", hint.Command("service", "install")))
			return 1
		}
	}
	if err != nil {
		e.Error("layerdeck service "+action+": ", err.Error(), out.Fix{})
		return 1
	}
	return 0
}

// warnBeforeInstall says what keeps the daemon from sending anything
// yet: a config it cannot use, or no link. Neither stops the install:
// the daemon reads the config again within seconds, so a link made later
// needs no restart.
func warnBeforeInstall(e *out.Out) {
	cfg, err := config.LoadReadOnly()
	for _, p := range problem.ForConfig(cfg, err) {
		e.Line(style.Warn, p.Summary+". The service is installed anyway and picks up the change by itself.",
			fmt.Sprintf("warning: %s. Fix: %s. The service is installed anyway and picks up the change by itself.", p.Summary, p.Fix))
		if e.IsStyled() {
			e.Try(out.Fix{Text: style.Capital(p.Fix)})
		}
	}
}
