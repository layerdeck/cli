// Package problem names what is wrong with this computer's Layerdeck
// setup, each with its fix. The daemon reports them on the control socket;
// status and doctor show them. A summary or a fix never holds a token or
// an access code, and every command in a fix comes from hint.Command.
package problem

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/service"
)

const (
	ConfigUnreadable   = "config_unreadable"
	TokenUnreadable    = "token_unreadable"
	NotLinked          = "not_linked"
	TokenRejected      = "token_rejected"
	OutboxFull         = "outbox_full"
	DaemonNotRunning   = "daemon_not_running"
	DaemonNotAnswering = "daemon_not_answering"
	OtherFolders       = "other_folders"
	ServiceMissing     = "service_missing"
	ServiceStopped     = "service_stopped"
	DaemonOutdated     = "daemon_outdated"
)

// ConfigFile is the config's path, absolute when it can be made so.
func ConfigFile() string { return absolute(config.Path()) }

func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// Config: the config cannot be read or is newer than this binary. The
// summary holds only the cause: a BrokenError's or a NewerError's own
// advice would be a second fix. A newer config is valid, so its fix is a
// newer layerdeck, never replacing the config.
func Config(err error) control.Problem {
	var broken *config.BrokenError
	var newer *config.NewerError
	switch {
	case errors.As(err, &newer):
		return control.Problem{ID: ConfigUnreadable,
			Summary: fmt.Sprintf("the config %s is version %d, written by a newer layerdeck than this one, so nothing is sent", absolute(newer.Path), newer.Version),
			Fix:     "update layerdeck with: " + hint.Command("update")}
	case errors.As(err, &broken):
		return control.Problem{ID: ConfigUnreadable,
			Summary: fmt.Sprintf("the config %s cannot be read as a Layerdeck config (%v), so nothing is sent", absolute(broken.Path), broken.Err),
			Fix:     "fix or replace " + absolute(broken.Path) + ". A running daemon reads it again within seconds"}
	}
	return control.Problem{ID: ConfigUnreadable,
		Summary: fmt.Sprintf("the config cannot be used (%v), so nothing is sent", err),
		Fix:     "fix or replace " + ConfigFile() + ". A running daemon reads it again within seconds"}
}

// TokenFile: token_file is set and cannot be read.
func TokenFile(err error) control.Problem {
	return control.Problem{ID: TokenUnreadable,
		Summary: fmt.Sprintf("the token file cannot be read (%v), so nothing is sent", err),
		Fix:     "let this user read it, or point token_file in " + ConfigFile() + " at a file it can read"}
}

// Unlinked: no token.
func Unlinked() control.Problem {
	return control.Problem{ID: NotLinked,
		Summary: "this computer is not linked to a Layerdeck account, so prints wait in the outbox",
		Fix:     hint.Command("link")}
}

// Rejected: the server answered 401 to the token, and sending is paused.
func Rejected() control.Problem {
	return control.Problem{ID: TokenRejected,
		Summary: "the server rejected this computer's token (revoked?), so sending is paused until it is linked again, or until the event stream connects with this token again",
		Fix:     hint.Command("link")}
}

// Full: the outbox holds its cap of items.
func Full(waiting, max int) control.Problem {
	return control.Problem{ID: OutboxFull,
		Summary: fmt.Sprintf("the outbox is full (%d of %d items): new items push out older ones, plate images first", waiting, max),
		Fix:     "let this computer reach the server. See what waits with: " + hint.Command("outbox")}
}

// NoDaemon: nothing serves the control socket, and no service manager
// here could start it.
func NoDaemon() control.Problem {
	return control.Problem{ID: DaemonNotRunning,
		Summary: "the Layerdeck daemon is not running: nothing answers the website's Test button, and saved items go out only when the next slice sends them",
		Fix:     hint.Command("run")}
}

// notRunning is what a daemon that is not running leaves undone.
const notRunning = "nothing answers the website's Test button, and saved items go out only when the next slice sends them"

// NotRunning: nothing serves the control socket. The fix depends on the
// service (control.Service): with no service manager, run the daemon by
// hand (NoDaemon); with no unit, install the service; with a unit,
// start it, and see why it stopped in log (the daemon's log file).
func NotRunning(svc control.Service, log string) control.Problem {
	why := ""
	if log != "" {
		why = ". If it stops again, see why in " + log
	}
	switch {
	case svc.Manager == "" || svc.Manager == service.None:
		return NoDaemon()
	case svc.State == service.Missing:
		return control.Problem{ID: ServiceMissing,
			Summary: "the Layerdeck daemon is not running, and no service starts it: " + notRunning,
			Fix:     hint.Command("service", "install")}
	case svc.Running:
		// The unit runs, but its daemon does not answer here: it is still
		// starting, or it serves another socket (another runtime folder).
		return control.Problem{ID: DaemonNotRunning,
			Summary: fmt.Sprintf("the Layerdeck service %s runs, but no daemon answers on this computer's control socket: it is still starting, or it runs with another runtime folder", svc.Unit),
			Fix:     "wait a few seconds and check again with: " + hint.Command("status") + ". If it stays so, restart it with: " + hint.Command("service", "restart") + why}
	}
	return control.Problem{ID: ServiceStopped,
		Summary: fmt.Sprintf("the Layerdeck service %s is installed, but its daemon is not running: %s", svc.Unit, notRunning),
		Fix:     "start it with: " + hint.Command("service", "restart") + why}
}

// OldDaemon: the daemon runs exe, which is version onDisk now, but it
// still runs running, the program it started from. A service that runs
// it is restarted through Layerdeck, which works for a unit configured
// elsewhere too; a daemon started by hand is stopped and started again.
func OldDaemon(running, onDisk, exe string, svc control.Service) control.Problem {
	fix := "restart it with: " + hint.Command("service", "restart")
	if !svc.Running {
		fix = "stop the daemon (Ctrl-C where it runs) and start it again with: " + hint.Command("run")
	}
	return control.Problem{ID: DaemonOutdated,
		Summary: fmt.Sprintf("the daemon still runs layerdeck %s, but %s is %s now, so the server and the website see %s", running, exe, onDisk, running),
		Fix:     fix}
}

// NoAnswer: something holds the control socket but did not answer.
func NoAnswer(err error) control.Problem {
	return control.Problem{ID: DaemonNotAnswering,
		Summary: fmt.Sprintf("a Layerdeck daemon holds the control socket but did not answer (%v)", err),
		Fix:     "stop that daemon and start it again with: " + hint.Command("run")}
}

// Folders: the daemon reads another config or keeps another state folder
// than the command that asks, so the hook and the daemon would keep two
// outboxes.
func Folders(daemonConfig, daemonState, cliConfig, cliState string) control.Problem {
	return control.Problem{ID: OtherFolders,
		Summary: fmt.Sprintf("the daemon reads %s and keeps its outbox in %s, but this command reads %s and keeps it in %s",
			daemonConfig, daemonState, cliConfig, cliState),
		Fix: "start the daemon with the same --config, and the same state folder (XDG_STATE_HOME on Linux), as the slicer hook"}
}

// ForConfig is what a config and its token show, the first that applies:
// a config that cannot be used, a token file that cannot be read, no
// token. Never nil.
func ForConfig(cfg config.Config, loadErr error) []control.Problem {
	if loadErr != nil {
		return []control.Problem{Config(loadErr)}
	}
	token, err := cfg.TokenValue()
	switch {
	case err != nil:
		return []control.Problem{TokenFile(err)}
	case token == "":
		return []control.Problem{Unlinked()}
	}
	return []control.Problem{}
}
