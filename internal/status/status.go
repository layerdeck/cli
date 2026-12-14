// Package status is what `layerdeck status` shows: the running daemon's
// own report when one answers on the control socket, else one built from
// the config and the outbox, with the daemon marked not running. Either
// way a token shows only as set or not set.
package status

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/update"
)

// Options say where to ask and what to read when nobody answers.
type Options struct {
	Dial    netx.DialFunc
	Socket  string
	Store   *outbox.Store
	Version string // this binary's version, for the report with no daemon
	// Exe is this binary's file: a daemon that runs the same file but
	// reports another Version runs the old one (OldDaemonProblem).
	Exe     string
	Timeout time.Duration // control.CallTimeout when 0
	// Service is the background service that runs the daemon on this
	// computer, as its manager reports it; nil is none.
	Service func(context.Context) control.Service
	Log     string // the daemon's log, named in a fix
}

// ServiceOf is o.Service's answer, or the service.None one.
func ServiceOf(ctx context.Context, f func(context.Context) control.Service) control.Service {
	if f == nil {
		return service.NoneStatus()
	}
	return f(ctx)
}

// Collect is the daemon's report, with a Problem added when it reads
// another config or keeps another state folder than this process; or,
// when no daemon answers, Offline's, with the service's fix. Either way
// with the service as this computer's manager reports it. Printers and Problems are never nil,
// so the JSON shows them as arrays.
func Collect(ctx context.Context, o Options) control.Status {
	timeout := o.Timeout
	if timeout == 0 {
		timeout = control.CallTimeout
	}
	svc := ServiceOf(ctx, o.Service)
	st, err := control.GetStatus(ctx, o.Dial, o.Socket, timeout)
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		st = Offline(o, problem.NotRunning(svc, o.Log))
		st.Service = svc
		return st
	case err != nil:
		st = Offline(o, problem.NoAnswer(err))
		st.Service = svc
		return st
	}
	st.Service = svc
	if st.Update.Channels == nil {
		// A daemon from before the looks file: read it here.
		if cfg, err := config.LoadReadOnly(); err == nil {
			st.Update = update.WithLooks(st.Update, cfg)
		}
	}
	if st.Printers == nil {
		st.Printers = []control.Part{}
	}
	if st.Problems == nil {
		st.Problems = []control.Problem{}
	}
	if p, ok := FolderProblem(st); ok {
		st.Problems = append(st.Problems, p)
	}
	if p, ok := OldDaemonProblem(st, o.Exe, o.Version); ok {
		st.Problems = append(st.Problems, p)
	}
	return st
}

// OldDaemonProblem is the Problem of a daemon that runs exe, this binary's
// file, but reports another version than this binary's: the file was
// replaced (by install.sh, by hand, or an update that could not restart
// it) and the daemon still runs the program it started from, so the
// server and the website see the old version. A daemon that runs another
// file is not compared: what that file holds is not known here.
func OldDaemonProblem(st control.Status, exe, version string) (control.Problem, bool) {
	if st.Daemon != control.Running || st.Executable == "" || exe == "" || version == "" ||
		st.Version == version || !SameBinary(st.Executable, exe) {
		return control.Problem{}, false
	}
	return problem.OldDaemon(st.Version, version, exe, st.Service), true
}

// SameBinary reports whether paths a and b name the same file.
func SameBinary(a, b string) bool {
	if SamePath(a, b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// Offline is the report with no daemon to ask: the config, the outbox,
// and why, the last Problem.
func Offline(o Options, why control.Problem) control.Status {
	cfg, err := config.LoadReadOnly()
	token := ""
	if err == nil {
		token, _ = cfg.TokenValue()
	}
	st := control.Status{
		Daemon: control.NotRunning, Version: o.Version,
		Config: problem.ConfigFile(), StateDir: state.Dir(), Socket: o.Socket,
		Server: api.Shown(cfg.ServerOrDefault()), Token: control.PresenceOf(token),
		Listener: control.Part{Name: "listener", State: "stopped"},
		Outbox:   control.OutboxStatus{Waiting: o.Store.Count(), Rejected: len(o.Store.RejectedFiles())},
		Printers: []control.Part{},
		Problems: problem.ForConfig(cfg, err),
	}
	if st.Outbox.Waiting >= o.Store.MaxItems {
		st.Problems = append(st.Problems, problem.Full(st.Outbox.Waiting, o.Store.MaxItems))
	}
	st.Update = update.StatusOf(cfg, o.Version)
	if p, ok := update.ProblemOf(st.Update); ok {
		st.Problems = append(st.Problems, p)
	}
	st.Reports = control.Reports{CrashReports: cfg.CrashReportsOn()}
	st.Problems = append(st.Problems, why)
	return st
}

// FolderProblem is the Problem of a daemon that reads another config, or
// keeps another state folder, than this process: the hook would then save
// prints where the daemon never looks.
func FolderProblem(st control.Status) (control.Problem, bool) {
	cfg, dir := problem.ConfigFile(), state.Dir()
	if SamePath(st.Config, cfg) && SamePath(st.StateDir, dir) {
		return control.Problem{}, false
	}
	return problem.Folders(st.Config, st.StateDir, cfg, dir), true
}

// SamePath compares two paths as the OS does: without case on Windows.
func SamePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Text is the report as plain text, for a person or a log.
func Text(st control.Status) string {
	var b strings.Builder
	row := func(label, text string) { fmt.Fprintf(&b, "%-9s %s\n", label, text) }
	first := func(i int, label string) string {
		if i == 0 {
			return label
		}
		return ""
	}
	row("Layerdeck", st.Version)
	if st.Daemon == control.Running {
		row("Daemon", fmt.Sprintf("running since %s (run %s, pid %d)", st.StartedAt, st.RunID, st.PID))
	} else {
		row("Daemon", "not running")
	}
	if st.Service.Manager != "" {
		text := ServiceText(st.Service)
		if st.Service.Path != "" {
			text += ", " + st.Service.Path
		}
		row("Service", text)
	}
	row("Server", fmt.Sprintf("%s (token %s)", st.Server, st.Token))
	row("Config", st.Config)
	row("Listener", partText(st.Listener, false))
	o := st.Outbox
	waiting := fmt.Sprintf("%d waiting, %d rejected", o.Waiting, o.Rejected)
	if o.NextTry != "" {
		waiting += ", next try " + o.NextTry
	}
	if o.LastError != "" {
		waiting += " (" + o.LastError + ")"
	}
	row("Outbox", waiting)
	if st.Update.Channel != "" { // a report without it names no channel
		for i, l := range Updates(st, time.Now()).Plain() {
			row(first(i, "Updates"), l)
		}
	}
	_, reports := Reports(st.Reports, st.Daemon == control.Running)
	row("Reports", reports)
	if len(st.Printers) == 0 {
		row("Printers", "none watched")
	}
	for i, p := range st.Printers {
		row(first(i, "Printers"), partText(p, true))
	}
	if len(st.Problems) == 0 {
		row("Problems", "none")
	}
	for i, p := range st.Problems {
		row(first(i, "Problems"), p.Summary)
		row("", "  fix: "+p.Fix)
	}
	return b.String()
}

// ServiceText is the service in a few words: its unit, its manager, and
// whether it is installed, managed elsewhere, and running.
func ServiceText(svc control.Service) string {
	switch {
	case svc.Manager == service.None:
		return "no service manager on this computer"
	case svc.State == service.Missing:
		return "not installed (" + svc.Manager + ")"
	}
	text := svc.Unit + " (" + svc.Manager
	if svc.State == service.Managed {
		text += ", managed outside Layerdeck"
	}
	text += ")"
	if svc.Running {
		return text + ", running"
	}
	return text + ", not running"
}

func partText(p control.Part, named bool) string {
	s := p.State
	if named {
		s = p.Name + ": " + s
	}
	if p.Since != "" {
		s += " since " + p.Since
	}
	if p.Detail != "" {
		s += " (" + p.Detail + ")"
	}
	if p.LastTest != "" {
		s += ", last Test answered " + p.LastTest
	}
	if job := JobText(p.Job); job != "" {
		s += ", " + job
	}
	return s
}
