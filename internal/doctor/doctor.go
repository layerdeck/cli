// Package doctor is `layerdeck doctor`: it checks this computer's setup
// and changes nothing. Each check says what it found and, when something
// is wrong, the fix. Only the token check talks to the server, and the
// command reads each channel's newest release from the website first;
// --offline skips both.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/watcher"
)

// Level is how a check came out. Only Fail makes doctor exit 1.
type Level string

const (
	OK   Level = "ok"
	Note Level = "note"
	Warn Level = "warn"
	Fail Level = "fail"
)

// Check is one finding.
type Check struct {
	Name   string
	Level  Level
	Detail string
	Fix    string
}

// Options say how to reach the server and the daemon.
type Options struct {
	Client  *api.Client
	Dial    netx.DialFunc
	Socket  string
	Store   *outbox.Store
	Offline bool // do not ask the server about the token
	// Service is the background service that runs the daemon on this
	// computer, as its manager reports it; nil is none.
	Service func(context.Context) control.Service
	Log     string // the daemon's log, named in a fix
	// Version is this binary's: the Updates lines compare with it when no
	// daemon runs. Releases is a look at the channels just made
	// (update.Look); nil shows the last saved one.
	Version  string
	Releases *update.Looks
	// Exe is this binary's file: a daemon that runs it but reports
	// another version than Version runs the old program.
	Exe string
}

// Run makes every check, in the order a person fixes things.
func Run(ctx context.Context, o Options) []Check {
	cfg, cfgErr := config.LoadReadOnly()
	out := configChecks(cfg, cfgErr)
	out = append(out, folderCheck())
	token, link := linkCheck(cfg, cfgErr)
	out = append(out, link)
	server := cfg.ServerOrDefault()
	out = append(out, serverCheck(server, cfgErr))
	usable := cfgErr == nil && token != "" && api.CheckServer(server) == nil
	out = append(out, tokenCheck(ctx, o, server, token, usable))
	svc := status.ServiceOf(ctx, o.Service)
	st, err := control.GetStatus(ctx, o.Dial, o.Socket, control.CallTimeout)
	out = append(out, serviceCheck(svc, err == nil))
	st.Service = svc
	out = append(out, daemonChecks(st, err, svc, o)...)
	out = append(out, outboxCheck(o.Store))
	out = append(out, reportsCheck(cfg, st, err == nil))
	return append(out, updateChecks(cfg, cfgErr, st, err == nil, o)...)
}

// reportsCheck is the Reports line: how the server took the daemon's last
// health report, and whether crash reports are on (from the config when
// no daemon answers). Nothing here is broken: anything but OK is a note.
func reportsCheck(cfg config.Config, st control.Status, daemonRuns bool) Check {
	r := st.Reports
	if !daemonRuns {
		r = control.Reports{CrashReports: cfg.CrashReportsOn()}
	}
	lv, text := status.Reports(r, daemonRuns)
	c := Check{Name: "reports", Level: OK, Detail: text}
	if lv != style.Good {
		c.Level = Note
	}
	return c
}

// updateChecks are the Updates lines of status and the status screen: the
// setting, then each channel's newest release, from the last look (the
// command looks first unless --offline). A newer release, or a website
// that could not be asked, is a note: nothing here is broken.
func updateChecks(cfg config.Config, cfgErr error, st control.Status, daemonRuns bool, o Options) []Check {
	if cfgErr != nil {
		return []Check{{Name: "updates", Level: Note, Detail: "not checked: the config cannot be read"}}
	}
	if !daemonRuns {
		st = control.Status{Version: o.Version, Update: update.StatusOf(cfg, o.Version)}
	} else if st.Update.Channels == nil {
		st.Update = update.WithLooks(st.Update, cfg)
	}
	if o.Releases != nil {
		st.Update = update.Shown(st.Update, cfg, *o.Releases)
	}
	u := status.Updates(st, time.Now())
	out := []Check{{Name: "updates", Level: OK, Detail: u.Setting}}
	if u.Remote != "" {
		lv := OK
		if u.RemoteLevel == style.Warn || u.RemoteLevel == style.Bad {
			lv = Note
		}
		out = append(out, Check{Name: "updates", Level: lv, Detail: u.Remote})
	}
	for _, l := range u.Lines {
		lv := OK
		if l.Failed || l.Level == style.Warn {
			lv = Note
		}
		out = append(out, Check{Name: "updates", Level: lv, Detail: style.Pad(l.Channel, 13) + l.Text})
	}
	return out
}

func configChecks(cfg config.Config, cfgErr error) []Check {
	if cfgErr != nil {
		p := problem.Config(cfgErr)
		return []Check{{Name: "config", Level: Fail, Detail: p.Summary, Fix: p.Fix}}
	}
	path := problem.ConfigFile()
	detail := path
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		if cfg.ImportedFrom != "" {
			detail += " (not written yet: would import " + cfg.ImportedFrom + ", the Python client's settings, at the next run. Doctor changes nothing)"
		} else {
			detail += " (not written yet: every setting is its default)"
		}
	}
	out := []Check{{Name: "config", Level: OK, Detail: detail}}
	if why := config.ReadOnly(); why != "" {
		out = append(out, Check{Name: "config", Level: Note, Detail: "read-only: " + why + ". Layerdeck changes nothing in it"})
	}
	return out
}

func folderCheck() Check {
	for _, dir := range []string{state.Dir(), state.OutboxDir()} {
		err := fsx.CheckDir(dir)
		var unsafe *fsx.UnsafeDirError
		switch {
		case errors.As(err, &unsafe):
			// Its sentence already names the fix.
			return Check{Name: "folders", Level: Fail, Detail: err.Error()}
		case err != nil:
			return Check{Name: "folders", Level: Fail, Detail: err.Error(),
				Fix: "make " + dir + " a folder this user can read and write, or remove what is in its way"}
		}
	}
	return Check{Name: "folders", Level: OK, Detail: "state in " + state.Dir()}
}

func linkCheck(cfg config.Config, cfgErr error) (string, Check) {
	if cfgErr != nil {
		return "", Check{Name: "link", Level: Note, Detail: "not checked: the config cannot be read"}
	}
	token, err := cfg.TokenValue()
	switch {
	case err != nil:
		p := problem.TokenFile(err)
		return "", Check{Name: "link", Level: Fail, Detail: p.Summary, Fix: p.Fix}
	case token == "":
		p := problem.Unlinked()
		return "", Check{Name: "link", Level: Fail, Detail: p.Summary, Fix: p.Fix}
	}
	return token, Check{Name: "link", Level: OK, Detail: "token set"}
}

func serverCheck(server string, cfgErr error) Check {
	if cfgErr != nil {
		return Check{Name: "server", Level: Note, Detail: "not checked: the config cannot be read"}
	}
	if err := api.CheckServer(server); err != nil {
		return Check{Name: "server", Level: Fail, Detail: err.Error(), Fix: "set an https address as server in " + problem.ConfigFile()}
	}
	return Check{Name: "server", Level: OK, Detail: api.Shown(server)}
}

// tokenCheck asks the server whether it accepts the token, with a
// read-only request a script token may make.
func tokenCheck(ctx context.Context, o Options, server, token string, usable bool) Check {
	switch {
	case o.Offline:
		return Check{Name: "token", Level: Note, Detail: "not checked with the server (--offline)"}
	case !usable:
		return Check{Name: "token", Level: Note, Detail: "not checked: fix the config, the link and the server first"}
	}
	ctx, cancel := context.WithTimeout(ctx, api.Timeout)
	defer cancel()
	_, _, err := o.Client.Do(ctx, http.MethodGet, server, "/v1/bridge/printers", nil, token)
	var he *api.HTTPError
	switch {
	case err == nil:
		return Check{Name: "token", Level: OK, Detail: "the server accepts it"}
	case errors.As(err, &he) && he.Status == http.StatusUnauthorized:
		return Check{Name: "token", Level: Fail, Detail: "the server rejected this computer's token (revoked?)", Fix: problem.Rejected().Fix}
	case errors.As(err, &he):
		return Check{Name: "token", Level: Warn, Detail: fmt.Sprintf("the server answered %d", he.Status), Fix: "try again in a few minutes"}
	}
	return Check{Name: "token", Level: Warn, Detail: fmt.Sprintf("the server could not be reached (%v)", err),
		Fix: "check this computer's network. Saved items wait in the outbox meanwhile"}
}

// checkedHere are the daemon's Problems doctor finds itself, from the
// same config and outbox (a daemon reading other ones is a Fail of its
// own): showing them again would say one thing twice. Any other Problem
// of the daemon, a paused token above all, is a failure with its fix.
var checkedHere = map[string]bool{
	problem.ConfigUnreadable: true,
	problem.TokenUnreadable:  true,
	problem.NotLinked:        true,
	problem.OutboxFull:       true,
	problem.OtherFolders:     true,
}

// serviceCheck is the background service. With no daemon running, the
// daemon check carries the fix, so this one says only what is there.
func serviceCheck(svc control.Service, daemonRuns bool) Check {
	c := Check{Name: "service", Level: OK, Detail: status.ServiceText(svc)}
	if svc.Path != "" {
		c.Detail += ", " + svc.Path
	}
	switch {
	case svc.Manager == service.None:
		c.Level, c.Detail = Note, "no service manager on this computer, so the daemon runs only while it is started by hand or by your own supervisor"
	case svc.State == service.Missing:
		c.Level, c.Detail = Note, "not installed, so the daemon does not start by itself at login"
		if daemonRuns {
			c.Fix = "run it in the background with: " + hint.Command("service", "install")
		}
	case !svc.Running:
		c.Level = Warn
	}
	return c
}

func daemonChecks(st control.Status, err error, svc control.Service, o Options) []Check {
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		p := problem.NotRunning(svc, o.Log)
		return []Check{{Name: "daemon", Level: Warn, Detail: p.Summary, Fix: p.Fix}}
	case err != nil:
		p := problem.NoAnswer(err)
		return []Check{{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix}}
	}
	out := []Check{{Name: "daemon", Level: OK, Detail: fmt.Sprintf("running since %s (run %s, version %s)", st.StartedAt, st.RunID, st.Version)}}
	if p, ok := status.FolderProblem(st); ok {
		out = append(out, Check{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix})
	}
	if p, ok := status.OldDaemonProblem(st, o.Exe, o.Version); ok {
		out = append(out, Check{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix})
	}
	for _, p := range st.Problems {
		if !checkedHere[p.ID] {
			out = append(out, Check{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix})
		}
	}
	l := st.Listener
	if l.State == listen.StateConnected {
		detail := "connected to the website"
		if l.LastTest != "" {
			detail += ", last Test answered " + l.LastTest
		}
		out = append(out, Check{Name: "listener", Level: OK, Detail: detail})
	} else {
		detail := l.State
		if l.Detail != "" {
			detail += ": " + l.Detail
		}
		out = append(out, Check{Name: "listener", Level: Warn, Detail: detail, Fix: listenerFix(l.State)})
	}
	for _, p := range st.Printers {
		out = append(out, printerCheck(p))
	}
	return out
}

// printerCheck is one printer's watcher. The detail of a watcher's own
// state other than connected or connecting is a problem's sentence that
// already names its fix, so it is shown as is; the supervisor's states
// (starting, failed, stopped) and an unknown one get a fix here.
func printerCheck(p control.Part) Check {
	detail := p.Name + ": " + p.State
	if p.Detail != "" {
		detail += " (" + p.Detail + ")"
	}
	switch p.State {
	case watcher.StateConnected:
		return Check{Name: "printer", Level: OK, Detail: detail}
	case watcher.StateConnecting, daemon.StateStarting, daemon.StatePaused:
		// Passing: connecting's detail is the address it connects to, and
		// paused's the command that uses the printer for a while.
		return Check{Name: "printer", Level: Note, Detail: detail}
	case daemon.StateFailed:
		// The detail names the error and when it is tried again.
		return Check{Name: "printer", Level: Warn, Detail: detail,
			Fix: "it is retried automatically. If it keeps failing, check that the printer is on and reachable from this computer, then " + checkAgain()}
	case daemon.StateStopped:
		return Check{Name: "printer", Level: Warn, Detail: detail, Fix: stoppedFix()}
	case "":
		return Check{Name: "printer", Level: Warn, Detail: p.Name + ": the state is unknown", Fix: againFix()}
	}
	return Check{Name: "printer", Level: Warn, Detail: detail}
}

func againFix() string { return "wait a few seconds and " + checkAgain() }

func checkAgain() string { return "check again with: " + hint.Command("doctor") }

// stoppedFix is the fix for a part the daemon stopped: it does so only
// while it shuts down or applies a changed config, for a moment.
func stoppedFix() string {
	return "the daemon stops a part only for a moment, while it shuts down or applies a changed config, so " + againFix() +
		". If it stays stopped, start the daemon again with: " + hint.Command("run")
}

// listenerFix is the fix for a stream that is not connected, when its
// detail does not already name one: not_linked's and token_rejected's
// details are a problem's sentence with its fix.
func listenerFix(state string) string {
	switch state {
	case listen.StateRetrying:
		return "check this computer's network. The daemon reconnects by itself, and saved items wait in the outbox meanwhile"
	case listen.StateConnecting, daemon.StateStarting:
		return againFix()
	case listen.StateConfigError:
		return "once what it names is fixed, the daemon reads the config again within seconds. Then " + checkAgain()
	case listen.StateServerInvalid:
		return "set an https address as server in " + problem.ConfigFile() + ". The daemon reads it again within seconds. Then " + checkAgain()
	case daemon.StateFailed:
		return "it is retried automatically. If it keeps failing, check this computer's network, then " + checkAgain()
	case daemon.StateStopped:
		return stoppedFix()
	}
	return ""
}

func outboxCheck(s *outbox.Store) Check {
	waiting, rejected := s.Count(), len(s.RejectedFiles())
	detail := fmt.Sprintf("%d waiting, %d rejected", waiting, rejected)
	switch {
	case waiting >= s.MaxItems:
		p := problem.Full(waiting, s.MaxItems)
		return Check{Name: "outbox", Level: Fail, Detail: p.Summary, Fix: p.Fix}
	case rejected > 0:
		return Check{Name: "outbox", Level: Note, Detail: detail + ", the server refused those", Fix: "see why with: " + hint.Command("outbox")}
	}
	return Check{Name: "outbox", Level: OK, Detail: detail}
}

// Print writes each check on a line, its fix on the next, and returns 1
// when one failed.
func Print(w io.Writer, checks []Check) int { return PrintStyled(w, checks, style.Plain) }

// PrintStyled is Print, dressed for a terminal when s is one: a mark per
// check, its fix under it, and a tally at the end.
func PrintStyled(w io.Writer, checks []Check, s style.Style) int {
	if s.IsTerminal() {
		return pretty(w, checks, s)
	}
	code := 0
	for _, c := range checks {
		fmt.Fprintf(w, "%-4s  %-8s  %s\n", c.Level, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(w, "%-4s  %-8s  fix: %s\n", "", "", c.Fix)
		}
		if c.Level == Fail {
			code = 1
		}
	}
	return code
}
