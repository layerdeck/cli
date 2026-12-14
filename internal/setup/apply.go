package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/watcher"
)

// How long Apply waits for each thing it checks, and how often it looks.
type Waits struct {
	Daemon, Printers, Test time.Duration
	Every                  time.Duration
}

// DefaultWaits are a person's: a Test is pressed by hand.
var DefaultWaits = Waits{Daemon: 20 * time.Second, Printers: 45 * time.Second, Test: 3 * time.Minute, Every: 500 * time.Millisecond}

// ApplyStep is one step of the apply list: its name, what it does in a
// few words, and the step.
type ApplyStep struct {
	Name, Doing string
	Run         func(ctx context.Context) []Check
}

// chosen is the printers to set up: chosen, driven by this client, with
// an address.
func (st State) chosen() []Printer {
	if st.Skip[StepPrinters] {
		return nil
	}
	var out []Printer
	for _, p := range st.Printers.Rows {
		if p.Chosen && p.Supported && p.Address != "" {
			out = append(out, p)
		}
	}
	return out
}

// Steps is the apply list for st: write the config, install the unit,
// start the daemon, connect each printer, answer a Test. A step that
// fails says its fix and the next ones still run, each saying what it
// could not check.
func Steps(d Deps, st State, w Waits) []ApplyStep {
	d.defaults()
	running := false
	installed := false
	// A watcher's state from before this apply says nothing about the
	// settings it writes.
	start := d.Now().Truncate(time.Second)
	return []ApplyStep{
		{Name: "Config", Doing: "Writing the config…", Run: func(ctx context.Context) []Check { return []Check{writeConfig(d, st)} }},
		{Name: "Service", Doing: "Installing the service…", Run: func(ctx context.Context) []Check {
			c := installService(ctx, d, st)
			installed = c.Level == style.Good
			return []Check{c}
		}},
		{Name: "Daemon", Doing: "Waiting for the daemon to answer…", Run: func(ctx context.Context) []Check {
			c := startDaemon(ctx, d, st, w, installed)
			running = c.Level == style.Good
			return []Check{c}
		}},
		{Name: "Printers", Doing: "Waiting for each printer to connect…", Run: func(ctx context.Context) []Check {
			return connectPrinters(ctx, d, st, w, running, start)
		}},
		{Name: "Test", Doing: "Waiting for a Test from the website…", Run: func(ctx context.Context) []Check { return []Check{answerTest(ctx, d, st, w, running)} }},
	}
}

// change is the config change st makes: each chosen printer's entry,
// auto-update, the channel, crash reports and remote update.
func (st State) change(c *config.Config) bool {
	before, _ := json.Marshal(*c)
	if !st.Skip[StepUpdates] {
		if !st.Updates.KeepAuto {
			auto := st.Updates.Auto
			c.AutoUpdate = &auto
		}
		if !st.Updates.KeepChannel && (st.Updates.Channel != "stable" || c.UpdateChannel != "") {
			c.UpdateChannel = st.Updates.Channel
		}
		if !st.Updates.KeepCrashes && st.Updates.Crashes != c.CrashReportsOn() {
			on := st.Updates.Crashes
			c.CrashReports = &on
		}
		if !st.Updates.KeepRemote && st.Updates.Remote != c.RemoteUpdateOn() {
			on := st.Updates.Remote
			c.RemoteUpdate = &on
		}
	}
	for _, p := range st.chosen() {
		i := entryIndex(c.Printers, p.Serial)
		if i < 0 {
			c.Printers = append(c.Printers, config.Printer{Serial: p.Serial})
			i = len(c.Printers) - 1
		}
		e := &c.Printers[i]
		if p.PrinterID != "" {
			e.PrinterID = p.PrinterID
		}
		if p.Name != "" {
			e.Name = p.Name
		}
		e.IP = p.Address
		switch {
		case p.Code != "":
			e.AccessCode, e.AccessCodeFile = p.Code, ""
		case p.CodeFile != "":
			e.AccessCode, e.AccessCodeFile = "", p.CodeFile
		}
		if p.NewPin != "" {
			e.CertSHA256 = p.NewPin
		}
		if p.NewFTPSPin != "" {
			e.FTPSCertSHA256 = p.NewFTPSPin
		}
		e.Enabled = nil
	}
	after, _ := json.Marshal(*c)
	return !bytes.Equal(before, after)
}

// Lines is what to put by hand in a config that cannot be written: only
// what the apply would change, never an access code, only where it goes.
func (st State) Lines() []string {
	before := st.Cfg
	before.Printers = slices.Clone(st.Cfg.Printers)
	after := before
	after.Printers = slices.Clone(before.Printers)
	if !st.change(&after) {
		return nil
	}
	var out []string
	if !reflect.DeepEqual(before.AutoUpdate, after.AutoUpdate) && after.AutoUpdate != nil {
		out = append(out, config.Line("auto_update", *after.AutoUpdate)+",")
	}
	if before.UpdateChannel != after.UpdateChannel {
		out = append(out, config.Line("update_channel", after.UpdateChannel)+",")
	}
	if !reflect.DeepEqual(before.CrashReports, after.CrashReports) && after.CrashReports != nil {
		out = append(out, config.Line("crash_reports", *after.CrashReports)+",")
	}
	if !reflect.DeepEqual(before.RemoteUpdate, after.RemoteUpdate) && after.RemoteUpdate != nil {
		out = append(out, config.Line("remote_update", *after.RemoteUpdate)+",")
	}
	for _, e := range after.Printers {
		i := entryIndex(before.Printers, e.Serial)
		var was config.Printer
		if i >= 0 {
			was = before.Printers[i]
		}
		if reflect.DeepEqual(was, e) {
			continue
		}
		parts := []string{config.Line("serial", e.Serial)}
		add := func(key string, now, then string) {
			if now != then && now != "" {
				parts = append(parts, config.Line(key, now))
			}
		}
		add("ip", e.IP, was.IP)
		add("printer_id", e.PrinterID, was.PrinterID)
		add("name", e.Name, was.Name)
		add("cert_sha256", e.CertSHA256, was.CertSHA256)
		add("ftps_cert_sha256", e.FTPSCertSHA256, was.FTPSCertSHA256)
		add("access_code_file", e.AccessCodeFile, was.AccessCodeFile)
		if e.AccessCode != was.AccessCode && e.AccessCode != "" {
			parts = append(parts, `"access_code": "<the code on its screen>"`)
		}
		if was.AccessCode != "" && e.AccessCode == "" {
			parts = append(parts, `without "access_code"`)
		}
		if was.Enabled != nil && e.Enabled == nil {
			parts = append(parts, `without "enabled"`)
		}
		out = append(out, "in \"printers\": {"+strings.Join(parts, ", ")+"}")
	}
	return out
}

func writeConfig(d Deps, st State) Check {
	const name = "Config"
	if st.CfgErr != nil {
		return Check{Name: name, Level: style.Bad, Detail: "The config cannot be read: " + st.CfgErr.Error() + ".",
			Fix: "Fix it or move it aside, then run: " + d.Command("init")}
	}
	err := d.Update(func(c *config.Config) (bool, error) { return st.change(c), nil })
	var ro *config.ReadOnlyError
	switch {
	case errors.As(err, &ro):
		lines := st.Lines()
		if len(lines) == 0 {
			return Check{Name: name, Level: style.Good, Detail: "read-only, and nothing in it needs to change"}
		}
		return Check{Name: name, Level: style.Warn, Detail: "Nothing was written: " + err.Error() + ".",
			Fix: "Put these lines in it, where it is managed:", Lines: lines}
	case err != nil:
		return Check{Name: name, Level: style.Bad, Detail: "Could not write the config: " + err.Error() + ".",
			Fix: "Fix what it names, then run: " + d.Command("init")}
	}
	return Check{Name: name, Level: style.Good, Detail: "saved"}
}

func installService(ctx context.Context, d Deps, st State) Check {
	const name = "Service"
	switch {
	case st.Skip[StepBackground] || !st.Background.Install:
		return Check{Name: name, Level: style.Info, Detail: "skipped. Install it later with: " + d.Command("service", "install")}
	case d.Install == nil:
		return Check{Name: name, Level: style.Warn, Detail: "No service manager here, so nothing starts the daemon at login.",
			Fix: "Start it under your own supervisor with: " + d.Command("run")}
	}
	out, err := d.Install(ctx, st.Background.Linger)
	lines := nonEmpty(out)
	if err != nil {
		return Check{Name: name, Level: style.Bad, Detail: "Could not install it: " + err.Error(), Lines: lines}
	}
	return Check{Name: name, Level: style.Good, Detail: "installed and started", Lines: lines}
}

func nonEmpty(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimRight(l, " \r"); strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// poll calls look every w.Every until it says done or for passes.
func poll(ctx context.Context, d Deps, wait, every time.Duration, look func() bool) bool {
	deadline := d.Now().Add(wait)
	for {
		if look() {
			return true
		}
		if !d.Now().Before(deadline) || d.Sleep(ctx, every) != nil {
			return false
		}
	}
}

func startDaemon(ctx context.Context, d Deps, st State, w Waits, installed bool) Check {
	const name = "Daemon"
	var last error
	up := func() bool {
		_, last = d.Daemon(ctx)
		return last == nil
	}
	if installed {
		if poll(ctx, d, w.Daemon, w.Every, up) {
			_ = d.Reload(ctx) // a unit managed elsewhere may not have restarted
			return Check{Name: name, Level: style.Good, Detail: "running"}
		}
		return Check{Name: name, Level: style.Bad, Detail: fmt.Sprintf("The service was started, but the daemon does not answer (%v).", last),
			Fix: "See what it says with: " + d.Command("status")}
	}
	if !up() {
		if errors.Is(last, control.ErrNoDaemon) {
			return Check{Name: name, Level: style.Warn, Detail: "not running, so nothing follows the printers yet.",
				Fix: "Start it with: " + d.Command("service", "install") + " (or run it yourself: " + d.Command("run") + ")"}
		}
		return Check{Name: name, Level: style.Bad, Detail: fmt.Sprintf("It does not answer (%v).", last), Fix: "See what it says with: " + d.Command("status")}
	}
	if err := d.Reload(ctx); err != nil {
		return Check{Name: name, Level: style.Good, Detail: fmt.Sprintf("running, and reads the new settings within a few seconds (%v)", err)}
	}
	return Check{Name: name, Level: style.Good, Detail: "running, and read the new settings"}
}

// fails are the watcher states only a person can fix.
var fails = []string{watcher.StateNoAddress, watcher.StateNoAccessCode, watcher.StateNotTrusted, watcher.StateCertificateChanged,
	watcher.StateAccessRefused, watcher.StateCAFile, watcher.StateWrongPrinter, watcher.StateArchived}

// stale says whether a part's state began before the apply did.
func stale(p control.Part, start time.Time) bool {
	since, err := time.Parse(time.RFC3339, p.Since)
	return err == nil && since.Before(start)
}

func connectPrinters(ctx context.Context, d Deps, st State, w Waits, running bool, start time.Time) []Check {
	chosen := st.chosen()
	if len(chosen) == 0 {
		return []Check{{Name: "Printers", Level: style.Info, Detail: "none chosen"}}
	}
	if !running {
		return []Check{{Name: "Printers", Level: style.Info, Detail: "not checked: the daemon is not running"}}
	}
	parts := map[string]control.Part{}
	settled := func() bool {
		s, err := d.Daemon(ctx)
		if err != nil {
			return false
		}
		for _, p := range s.Printers {
			parts[strings.ToUpper(status.PrinterName(p.Name))] = p
		}
		for _, p := range chosen {
			part, ok := parts[strings.ToUpper(p.Serial)]
			failed := slices.Contains(fails, part.State) && !stale(part, start)
			if !ok || (part.State != watcher.StateConnected && !failed) {
				return false
			}
		}
		return true
	}
	poll(ctx, d, w.Printers, w.Every, settled)
	var out []Check
	for _, p := range chosen {
		part, ok := parts[strings.ToUpper(p.Serial)]
		c := Check{Name: p.Label()}
		switch {
		case !ok:
			c.Level, c.Detail = style.Warn, "the daemon does not follow it yet."
			c.Fix = "It picks it up from your account within 5 minutes. See it with: " + d.Command("status")
		case part.State == watcher.StateConnected:
			c.Level, c.Detail = style.Good, "connected"
		case slices.Contains(fails, part.State):
			c.Level, c.Detail = style.Bad, status.Words(part.State)+": "+part.Detail
		default:
			c.Level, c.Detail = style.Warn, "still "+status.Words(part.State)
			if part.Detail != "" {
				c.Detail += ": " + part.Detail
			}
			c.Fix = "It keeps trying. See it with: " + d.Command("status")
		}
		out = append(out, c)
	}
	return out
}

// TestPage is where the website's Test button is.
func (st State) TestPage() string { return st.sitePage("/workshop/scripts", "Scripts") }

func answerTest(ctx context.Context, d Deps, st State, w Waits, running bool) Check {
	const name = "Test"
	press := "Press Test on " + st.TestPage() + ". The Overview of " + d.Command() + " shows when it was last answered."
	switch {
	case w.Test <= 0:
		return Check{Name: name, Level: style.Info, Detail: "skipped. " + press}
	case !running:
		return Check{Name: name, Level: style.Info, Detail: "not checked: the daemon is not running. " + press}
	}
	s, _ := d.Daemon(ctx)
	before := s.Listener.LastTest
	var l control.Part
	answered := poll(ctx, d, w.Test, w.Every, func() bool {
		s, err := d.Daemon(ctx)
		l = s.Listener
		return err == nil && l.LastTest != "" && l.LastTest != before
	})
	switch {
	case answered:
		return Check{Name: name, Level: style.Good, Detail: "answered"}
	case ctx.Err() != nil:
		return Check{Name: name, Level: style.Info, Detail: "skipped. " + press}
	case l.State == daemon.StateStarting || l.State == listen.StateConnecting:
		return Check{Name: name, Level: style.Warn, Detail: "the daemon is still connecting to the website.", Fix: press}
	case l.State != listen.StateConnected && l.State != "":
		return Check{Name: name, Level: style.Bad, Detail: "The daemon is not connected to the website: " + strings.TrimSpace(status.Words(l.State)+" "+l.Detail),
			Fix: "Once it connects, " + press}
	}
	return Check{Name: name, Level: style.Warn, Detail: fmt.Sprintf("No Test came within %s.", w.Test.Round(time.Second)), Fix: press}
}
