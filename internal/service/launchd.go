package service

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

// LaunchdLabel is the one launchd agent. Python's agents are
// app.layerdeck.layerdeck-*, so the pyz never touches it.
const LaunchdLabel = "app.layerdeck.layerdeck"

const launchdWho = "nix-darwin, home-manager or a system package"

// launchdSystemWho is who manages an agent in /Library/LaunchAgents.
const launchdSystemWho = "the system's own configuration: nix-darwin, or a system package"

// bootstrapTries bounds the bootstraps after a bootout: launchd may
// still be removing the old job for a moment.
const bootstrapTries = 3

type launchdManager struct{ env Env }

func (m *launchdManager) Name() string { return Launchd }
func (m *launchdManager) Unit() string { return LaunchdLabel }

func (m *launchdManager) path() string {
	return filepath.Join(m.env.Home, "Library", "LaunchAgents", LaunchdLabel+".plist")
}

// systemPath is the agent in /Library/LaunchAgents, which launchd loads
// into every user's session: where nix-darwin puts its user agents.
func (m *launchdManager) systemPath() string {
	return filepath.Join(m.env.inRoot("/Library/LaunchAgents"), LaunchdLabel+".plist")
}

// agent is a plist with our name that launchd loads.
type agent struct {
	path   string
	system bool // in /Library/LaunchAgents
}

func (a agent) managed() bool { return a.system || ManagedElsewhere(a.path) }

func (a agent) who() string {
	if a.system {
		return launchdSystemWho
	}
	return launchdWho
}

// find is the agent: this user's, else the system-wide one. Empty when
// there is neither.
func (m *launchdManager) find() agent {
	if p := m.path(); exists(p) {
		return agent{path: p}
	}
	if p := m.systemPath(); exists(p) {
		return agent{path: p, system: true}
	}
	return agent{}
}

// LaunchdLog is where the agent's output goes.
func LaunchdLog(env Env) string { return filepath.Join(env.Home, "Library", "Logs", "layerdeck.log") }

func (m *launchdManager) domain() string { return "gui/" + strconv.Itoa(m.env.UID) }

func (m *launchdManager) target(label string) string { return m.domain() + "/" + label }

var plistEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// LaunchdPlist is the agent's plist, byte for byte what Python's
// plistlib.dumps(sort_keys=True) writes for it.
func LaunchdPlist(env Env) []byte {
	str := func(indent, s string) string { return indent + "<string>" + plistEscape.Replace(s) + "</string>\n" }
	key := func(indent, k string) string { return indent + "<key>" + k + "</key>\n" }
	log := LaunchdLog(env)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString(`<plist version="1.0">` + "\n<dict>\n")
	b.WriteString(key("\t", "EnvironmentVariables") + "\t<dict>\n" + key("\t\t", "LAYERDECK_SERVICE") + str("\t\t", "1") + "\t</dict>\n")
	b.WriteString(key("\t", "KeepAlive") + "\t<dict>\n" + key("\t\t", "SuccessfulExit") + "\t\t<false/>\n\t</dict>\n")
	b.WriteString(key("\t", "Label") + str("\t", LaunchdLabel))
	b.WriteString(key("\t", "ProgramArguments") + "\t<array>\n")
	for _, a := range env.Argv() {
		b.WriteString(str("\t\t", a))
	}
	b.WriteString("\t</array>\n")
	b.WriteString(key("\t", "RunAtLoad") + "\t<true/>\n")
	b.WriteString(key("\t", "StandardErrorPath") + str("\t", log))
	b.WriteString(key("\t", "StandardOutPath") + str("\t", log))
	b.WriteString(key("\t", "ThrottleInterval") + "\t<integer>60</integer>\n")
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func (m *launchdManager) launchctl(ctx context.Context, args ...string) (string, error) {
	return m.env.Run.Run(ctx, append([]string{"launchctl"}, args...)...)
}

func (m *launchdManager) logFix() string { return "see why in " + LaunchdLog(m.env) }

// plist reads a plist Layerdeck did not write: its label (ours when it
// names none) and what it runs.
func (m *launchdManager) plist(path string) Plist {
	p := Plist{Label: LaunchdLabel}
	if raw, err := os.ReadFile(path); err == nil {
		if read, err := ReadPlist(raw); err == nil {
			p.ProgramArguments = read.ProgramArguments
			if read.Label != "" {
				p.Label = read.Label
			}
		}
	}
	return p
}

func (m *launchdManager) Install(ctx context.Context, o InstallOptions) error {
	if err := m.env.refuseRoot("install"); err != nil {
		return err
	}
	if !m.env.Run.Has("launchctl") {
		return errors.New("no background service here: launchctl is not on this computer. Run the daemon by hand instead, and keep it running: " + hint.Command("run"))
	}
	found := m.find()
	if found.path != "" && found.managed() {
		return m.installManaged(ctx, found, o)
	}
	path := m.path()
	if sys := m.systemPath(); exists(sys) {
		// found is Layerdeck's own agent, with the same label.
		return fmt.Errorf("%s is configured outside Layerdeck (%s) at %s, and Layerdeck's own agent %s has the same label. Remove that agent with: %s, then run: %s",
			LaunchdLabel, launchdSystemWho, sys, path, hint.Command("service", "uninstall"), hint.Command("service", "install"))
	}
	if err := os.MkdirAll(filepath.Dir(LaunchdLog(m.env)), 0o755); err != nil {
		return fmt.Errorf("could not make the log folder %s (%w). Make it a folder this user can write, then run: %s",
			filepath.Dir(LaunchdLog(m.env)), err, hint.Command("service", "install"))
	}
	if err := writeFile(path, LaunchdPlist(m.env)); err != nil {
		return fmt.Errorf("could not write the agent %s (%w). Make %s a folder this user can write, then run: %s",
			path, err, filepath.Dir(path), hint.Command("service", "install"))
	}
	m.env.say(style.Good, fmt.Sprintf("wrote %s", path))
	if o.NoStart {
		m.env.say(style.Info, fmt.Sprintf("%s starts at your next login", LaunchdLabel))
		return nil
	}
	// A loaded agent keeps its old definition until it is booted out; one
	// that is not loaded makes bootout fail, which is fine.
	_, _ = m.launchctl(ctx, "bootout", m.target(LaunchdLabel))
	if err := m.bootstrap(ctx, path); err != nil {
		return err
	}
	m.env.say(style.Good, fmt.Sprintf("started %s", LaunchdLabel))
	return nil
}

// bootstrap loads the agent, which starts it (RunAtLoad), trying again
// while launchd still removes the job a bootout ended.
func (m *launchdManager) bootstrap(ctx context.Context, path string) error {
	var err error
	for i := range bootstrapTries {
		if i > 0 {
			m.env.sleep(time.Second)
		}
		if _, err = m.launchctl(ctx, "bootstrap", m.domain(), path); err == nil {
			return nil
		}
	}
	return failed("start "+LaunchdLabel, err, m.logFix())
}

func (m *launchdManager) installManaged(ctx context.Context, a agent, o InstallOptions) error {
	m.env.warn(fmt.Sprintf("%s is managed outside Layerdeck (%s): %s%s. Layerdeck will not replace it. To run this layerdeck, give it these ProgramArguments where it is configured: %s, and the environment variable LAYERDECK_SERVICE=1",
		filepath.Base(a.path), a.who(), a.path, linkTarget(a.path), hint.JoinPOSIX(m.env.Argv())))
	if o.NoStart {
		return nil
	}
	p := m.plist(a.path)
	if !RunsProgram(p.ProgramArguments, m.env.Program) {
		return notRunning(filepath.Base(a.path), a.path, m.env.Program)
	}
	if _, err := m.launchctl(ctx, "kickstart", "-k", m.target(p.Label)); err != nil {
		return failed("restart "+p.Label, err, m.logFix())
	}
	m.env.say(style.Good, fmt.Sprintf("restarted %s, which runs %s", p.Label, m.env.Program))
	return nil
}

func (m *launchdManager) Uninstall(ctx context.Context) error {
	if err := m.env.refuseRoot("uninstall"); err != nil {
		return err
	}
	found := m.find()
	switch {
	case found.path == "":
		m.env.say(style.Info, fmt.Sprintf("%s is not installed. Nothing to remove", LaunchdLabel))
		return nil
	case found.managed():
		return refuseDelete(filepath.Base(found.path), found.who(), found.path)
	}
	path := found.path
	sys := m.systemPath()
	// The job loaded under the label may be the system-wide agent's, which
	// stays; launchctl print names the plist it came from. An agent that
	// is not loaded makes bootout fail; it is stopped either way.
	if !exists(sys) || m.loadedFrom(ctx, path) {
		_, _ = m.launchctl(ctx, "bootout", m.target(LaunchdLabel))
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stopped %s, but could not delete %s (%w). Delete it by hand", LaunchdLabel, path, err)
	}
	m.env.say(style.Good, fmt.Sprintf("removed %s", path))
	if exists(sys) {
		m.env.say(style.Warn, fmt.Sprintf("%s is still configured outside Layerdeck (%s) at %s. Remove it there", LaunchdLabel, launchdSystemWho, sys))
	}
	return nil
}

// loadedFrom is whether the job loaded under our label came from path.
func (m *launchdManager) loadedFrom(ctx context.Context, path string) bool {
	out, err := m.launchctl(ctx, "print", m.target(LaunchdLabel))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "path = "); ok && v == path {
			return true
		}
	}
	return false
}

func (m *launchdManager) Restart(ctx context.Context) error {
	if err := m.env.refuseRoot("restart"); err != nil {
		return err
	}
	found := m.find()
	if found.path == "" {
		return ErrNotInstalled
	}
	label := LaunchdLabel
	managed := found.managed()
	if managed {
		p := m.plist(found.path)
		if !RunsProgram(p.ProgramArguments, m.env.Program) {
			return notRunning(filepath.Base(found.path), found.path, m.env.Program)
		}
		label = p.Label
	}
	if managed {
		if _, err := m.launchctl(ctx, "kickstart", "-k", m.target(label)); err != nil {
			return failed("restart "+label, err, m.logFix())
		}
	} else {
		// Our own agent is booted out and loaded again, as install does.
		// kickstart -k would wait out ThrottleInterval (60 s) when the job
		// started less than a minute ago, past CommandTimeout. bootout fails
		// when the agent is not loaded, which is fine: loading it starts it.
		_, _ = m.launchctl(ctx, "bootout", m.target(LaunchdLabel))
		if err := m.bootstrap(ctx, found.path); err != nil {
			return err
		}
	}
	m.env.say(style.Good, fmt.Sprintf("restarted %s", label))
	return nil
}

func (m *launchdManager) Status(ctx context.Context) control.Service {
	if !m.env.Run.Has("launchctl") {
		return NoneStatus()
	}
	st := control.Service{Manager: Launchd, Unit: LaunchdLabel, State: Missing}
	label := LaunchdLabel
	switch found := m.find(); {
	case found.path == "":
	case found.managed():
		st.State, st.Path = Managed, found.path
		label = m.plist(found.path).Label
	default:
		st.State, st.Path = Installed, found.path
	}
	out, err := m.launchctl(ctx, "print", m.target(label))
	st.Running = err == nil && strings.Contains(out, "state = running")
	return st
}
