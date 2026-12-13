// Package doctor is `layerdeck doctor`: it checks this computer's setup
// and changes nothing. Each check says what it found and, when something
// is wrong, the fix. Only the token check talks to the server, and
// --offline skips it.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/status"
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
}

// Run makes every check, in the order a person fixes things.
func Run(ctx context.Context, o Options) []Check {
	cfg, cfgErr := config.Load()
	out := configChecks(cfgErr)
	out = append(out, folderCheck())
	token, link := linkCheck(cfg, cfgErr)
	out = append(out, link)
	server := cfg.ServerOrDefault()
	out = append(out, serverCheck(server, cfgErr))
	usable := cfgErr == nil && token != "" && api.CheckServer(server) == nil
	out = append(out, tokenCheck(ctx, o, server, token, usable))
	st, err := control.GetStatus(ctx, o.Dial, o.Socket, control.CallTimeout)
	out = append(out, daemonChecks(st, err)...)
	return append(out, outboxCheck(o.Store))
}

func configChecks(cfgErr error) []Check {
	if cfgErr != nil {
		p := problem.Config(cfgErr)
		return []Check{{Name: "config", Level: Fail, Detail: p.Summary, Fix: p.Fix}}
	}
	path := problem.ConfigFile()
	detail := path
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		detail += " (not written yet: every setting is its default)"
	}
	out := []Check{{Name: "config", Level: OK, Detail: detail}}
	if why := config.ReadOnly(); why != "" {
		out = append(out, Check{Name: "config", Level: Note, Detail: "read-only: " + why + "; Layerdeck changes nothing in it"})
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
		Fix: "check this computer's network; saved items wait in the outbox meanwhile"}
}

func daemonChecks(st control.Status, err error) []Check {
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		p := problem.NoDaemon()
		return []Check{{Name: "daemon", Level: Warn, Detail: p.Summary, Fix: p.Fix}}
	case err != nil:
		p := problem.NoAnswer(err)
		return []Check{{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix}}
	}
	out := []Check{{Name: "daemon", Level: OK, Detail: fmt.Sprintf("running since %s (run %s, version %s)", st.StartedAt, st.RunID, st.Version)}}
	if p, ok := status.FolderProblem(st); ok {
		out = append(out, Check{Name: "daemon", Level: Fail, Detail: p.Summary, Fix: p.Fix})
	}
	l := st.Listener
	if l.State == listen.StateConnected {
		detail := "connected to the website"
		if l.LastTest != "" {
			detail += "; last Test answered " + l.LastTest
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
		level, detail := OK, p.Name+": "+p.State
		if p.State != "connected" {
			level = Warn
		}
		if p.Detail != "" {
			detail += " (" + p.Detail + ")"
		}
		out = append(out, Check{Name: "printer", Level: level, Detail: detail})
	}
	return out
}

// listenerFix is the fix for a stream that is not connected, when its
// detail does not already name one: the other states' details are a
// problem's sentence with its fix.
func listenerFix(state string) string {
	switch state {
	case listen.StateRetrying:
		return "check this computer's network; the daemon reconnects by itself, and saved items wait in the outbox meanwhile"
	case listen.StateConnecting:
		return "wait a few seconds and check again with: " + hint.Command("doctor")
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
		return Check{Name: "outbox", Level: Note, Detail: detail + "; the server refused those", Fix: "see why with: " + hint.Command("outbox")}
	}
	return Check{Name: "outbox", Level: OK, Detail: detail}
}

// Print writes each check on a line, its fix on the next, and returns 1
// when one failed.
func Print(w io.Writer, checks []Check) int {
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
