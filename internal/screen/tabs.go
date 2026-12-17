package screen

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/termsafe"
	"github.com/layerdeck/cli/internal/tui"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/watcher"
)

// Untested is the notice for a platform not yet tested on a real
// machine, in the words the website and the installers use; "" for a
// tested one.
func Untested(goos string, tested []string) string {
	if slices.Contains(tested, goos) {
		return ""
	}
	machine := "computer like this one"
	switch goos {
	case "darwin":
		machine = "Mac"
	case "windows":
		machine = "Windows PC"
	}
	return "Not yet tested on a real " + machine + ". It may not work. Please report what happens."
}

// overview is the Overview tab: the daemon, the service, the server, the
// listener, the outbox, updates, each printer with its job, and the
// problems with their fixes.
func (m Model) overview(w int) []string {
	st, now := m.data.st, m.d.Now()
	var out []string
	add := func(lines ...string) { out = append(out, lines...) }
	if st.Daemon == control.Running {
		text := "running"
		if ago := style.Ago(st.StartedAt, now); ago != "" {
			text += " for " + ago
		}
		add(m.kv(style.Good, "Daemon", text, w)...)
	} else {
		add(m.kv(style.Bad, "Daemon", m.s.Bad.Render("Daemon not running")+m.s.Dim.Render(", press s to start it"), w)...)
	}
	if svc := st.Service; svc.Manager != "" {
		lv := style.Warn
		if svc.Running {
			lv = style.Good
		}
		add(m.kv(lv, "Service", status.ServiceText(svc), w)...)
	}
	if st.Token == control.Set {
		add(m.kv(style.Good, "Server", status.Host(st.Server)+m.s.Dim.Render(", linked"), w)...)
		if a := m.data.account; a != nil {
			add(m.kv(style.Good, "Account", a.Text(), w)...)
		}
	} else {
		add(m.kv(style.Bad, "Server", status.Host(st.Server)+", "+m.s.Bad.Render("not linked"), w)...)
	}
	l := st.Listener
	listener := m.s.Tone(status.ListenerLevel(l.State), status.Words(l.State))
	if ago := style.Ago(l.LastTest, now); ago != "" {
		listener += m.s.Dim.Render(", last Test " + ago + " ago")
	}
	add(m.kv(status.ListenerLevel(l.State), "Listener", listener, w)...)
	add(m.kv(outboxLevel(st.Outbox), "Outbox", m.outboxText(st.Outbox), w)...)
	add(m.updates(w)...)
	add(m.reports(w)...)
	if notice := Untested(m.d.GOOS, Tested); notice != "" {
		add(m.kv(style.Warn, "Platform", notice, w)...)
	}
	add("", m.s.Title.Render("Printers"))
	rows := m.printers()
	if len(rows) == 0 {
		add("  " + m.s.Dim.Render("None yet. Add one on the website. The daemon finds it within 5 minutes."))
	}
	for _, p := range rows {
		lv, state := m.printerState(p)
		text := p.name + "  " + m.s.Tone(lv, state)
		if p.part != nil && p.part.Job != nil {
			text += m.s.Dim.Render(", ") + status.JobText(p.part.Job)
		}
		add(hanging("  "+m.s.Mark(lv)+" ", text, w)...)
	}
	add("")
	if len(st.Problems) == 0 {
		add(m.s.Good.Render("✓ No problems"))
		return out
	}
	n := "1 problem"
	if len(st.Problems) > 1 {
		n = strconv.Itoa(len(st.Problems)) + " problems"
	}
	add(m.s.Bad.Render("✗ " + n))
	for _, p := range st.Problems {
		add(hanging("  "+m.s.Bad.Render("•")+" ", p.Summary, w)...)
		if p.Fix != "" {
			add(hanging("    "+m.s.Accent.Render("fix")+" ", p.Fix, w)...)
		}
	}
	return out
}

// reports is the Reports line: the last health report and whether crash
// reports are on, the setting as the config has it now.
func (m Model) reports(w int) []string {
	r := m.data.st.Reports
	r.CrashReports = m.data.cfg.CrashReportsOn()
	lv, text := status.Reports(r, m.data.st.Daemon == control.Running)
	return m.kv(lv, "Reports", text, w)
}

func outboxLevel(o control.OutboxStatus) style.Level {
	switch {
	case o.Rejected > 0:
		return style.Bad
	case o.Waiting > 0:
		return style.Warn
	}
	return style.Good
}

func (m Model) outboxText(o control.OutboxStatus) string {
	if o.Waiting == 0 && o.Rejected == 0 {
		return "empty"
	}
	parts := []string{fmt.Sprintf("%d waiting", o.Waiting)}
	if o.Rejected > 0 {
		parts = append(parts, fmt.Sprintf("%d refused", o.Rejected))
	}
	if in := style.Until(o.NextTry, m.d.Now()); in != "" {
		if in == "now" {
			parts = append(parts, "next try now")
		} else {
			parts = append(parts, "next try in "+in)
		}
	}
	if o.LastError != "" {
		parts = append(parts, o.LastError)
	}
	return strings.Join(parts, ", ")
}

// updateChannelWidth is the width of the channel column under Updates:
// "pre-release" and two spaces.
const updateChannelWidth = 13

// updates is the Updates line, the setting as the config has it now, and
// under it a line per channel with its newest release, the followed
// channel first: the lines status and doctor print (update.Describe).
func (m Model) updates(w int) []string {
	u := m.updateStatus()
	r := update.Describe(update.Facts{Status: u, Current: m.current(), Daemon: m.data.st.Daemon == control.Running,
		Now: m.d.Now(), Command: m.d.Command})
	out := m.kv(r.Level, "Updates", r.Setting, w)
	const indent = 12
	if r.Remote != "" {
		out = append(out, hanging(strings.Repeat(" ", indent), m.s.Tone(r.RemoteLevel, r.Remote), w)...)
	}
	for _, l := range r.Lines {
		text := l.Text
		if m.looking && !l.Failed && text == update.NotChecked {
			text = "checking…"
		}
		if l.Level == style.Warn {
			text = m.s.Warn.Render(text)
		} else if l.Failed {
			text = m.s.Dim.Render(text)
		}
		out = append(out, hanging(strings.Repeat(" ", indent)+style.Pad(l.Channel, updateChannelWidth), text, w)...)
	}
	return out
}

// updateStatus is the status's update part with the setting as the
// config has it now, and the screen's own look when it has one.
func (m Model) updateStatus() control.UpdateStatus {
	u := m.data.st.Update
	u.AutoUpdate = m.data.cfg.AutoUpdate != nil && *m.data.cfg.AutoUpdate
	u.Channel = m.channel(m.data.cfg)
	if m.looks != nil {
		u = update.Shown(u, m.data.cfg, *m.looks)
	}
	return u
}

// current is the version the daemon runs, or this binary's with none.
func (m Model) current() string {
	if v := m.data.st.Version; v != "" {
		return v
	}
	return m.d.Version
}

// channel is the channel followed: update_channel, else the channel of
// the running version, as the daemon and update choose it.
func (m Model) channel(c config.Config) string {
	return update.ChannelOf(c, m.current())
}

// printerRow is one printer: its config entry, and the daemon's part for
// it when the daemon follows it.
type printerRow struct {
	serial, name string
	cfg          config.Printer
	inConfig     bool
	part         *control.Part
}

// printers is the config's printers in its order, then any the daemon
// follows that the config does not list.
func (m Model) printers() []printerRow {
	parts := map[string]*control.Part{}
	for i := range m.data.st.Printers {
		p := &m.data.st.Printers[i]
		parts[status.PrinterName(p.Name)] = p
	}
	var out []printerRow
	seen := map[string]bool{}
	for _, p := range m.data.cfg.Printers {
		if p.Serial == "" || seen[p.Serial] {
			continue
		}
		seen[p.Serial] = true
		name := p.Name
		if name == "" {
			name = p.Serial
		}
		out = append(out, printerRow{serial: p.Serial, name: name, cfg: p, inConfig: true, part: parts[p.Serial]})
	}
	for _, part := range m.data.st.Printers {
		serial := status.PrinterName(part.Name)
		if !seen[serial] && part.Name != serial {
			seen[serial] = true
			out = append(out, printerRow{serial: serial, name: serial, part: parts[serial]})
		}
	}
	return out
}

// printerState is how the printer's watcher stands, in a few words.
func (m Model) printerState(p printerRow) (style.Level, string) {
	switch {
	case p.inConfig && !p.cfg.On():
		return style.Info, "watcher off"
	case p.part != nil:
		return status.PrinterLevel(p.part.State), status.Words(p.part.State)
	case m.data.st.Daemon != control.Running:
		return style.Info, "not followed: the daemon is not running"
	case p.cfg.PrinterID == "":
		return style.Warn, "not followed: not on your account yet"
	}
	return style.Warn, "not followed yet"
}

type trustNeed int

const (
	trustNone trustNeed = iota
	trustFirst
	trustChanged
)

// trustOf says whether p's certificate can be trusted for the first
// time (`ams --serial`) or trusted again after it changed
// (`ams --serial --repin`).
func trustOf(p printerRow) trustNeed {
	if p.part != nil {
		switch p.part.State {
		case watcher.StateCertificateChanged:
			return trustChanged
		case watcher.StateNotTrusted:
			return trustFirst
		}
	}
	if p.inConfig && p.cfg.CertSHA256 == "" && p.cfg.CAFile == "" &&
		p.cfg.IP != "" && p.cfg.PrinterID != "" &&
		(p.cfg.AccessCode != "" || p.cfg.AccessCodeFile != "") {
		return trustFirst
	}
	return trustNone
}

func (m Model) openPrinter() (printerRow, bool) {
	for _, p := range m.printers() {
		if p.serial == m.detail {
			return p, true
		}
	}
	return printerRow{}, false
}

func (m Model) printersBody(w int) ([]string, int, func(int) int) {
	rows := m.printers()
	if len(rows) == 0 {
		return []string{m.s.Dim.Render("No printers yet. Add one on the website. The daemon finds it within 5 minutes.")}, 0, nil
	}
	t := tui.Table{Columns: []tui.Column{{Title: "PRINTER", Min: 8}, {Title: "STATE", Min: 9, Grow: true}, {Title: "JOB", Min: 24, Grow: true}},
		Selected: m.cursor[tabPrinters]}
	for _, p := range rows {
		lv, state := m.printerState(p)
		job := ""
		if p.part != nil {
			job = status.JobText(p.part.Job)
		}
		t.Rows = append(t.Rows, []string{p.name, m.s.Tone(lv, state), job})
	}
	return m.tableBody(w, nil, t)
}

// printerDetail is one printer: its state with the reason, its job, its
// settings and what its slots hold.
func (m Model) printerDetail(w int) []string {
	p, ok := m.openPrinter()
	if !ok {
		return nil
	}
	lv, state := m.printerState(p)
	out := []string{m.s.Title.Render(p.name) + "  " + m.s.Dim.Render(p.serial)}
	stateText := m.s.Tone(lv, state)
	if p.part != nil {
		if ago := style.Ago(p.part.Since, m.d.Now()); ago != "" && p.cfg.On() {
			stateText += m.s.Dim.Render(" for " + ago)
		}
	}
	out = append(out, m.kv(lv, "State", stateText, w)...)
	if p.part != nil && p.part.Detail != "" && p.cfg.On() {
		out = append(out, m.kv(style.Info, "Why", p.part.Detail, w)...)
	}
	if p.part != nil && p.part.Job != nil {
		out = append(out, m.kv(style.Good, "Job", status.JobText(p.part.Job), w)...)
	}
	partState := ""
	if p.part != nil && p.cfg.On() {
		partState = p.part.State
	}
	watcherLv, on := style.Good, "on"
	if !p.cfg.On() {
		watcherLv, on = style.Info, "off"
	}
	out = append(out, m.kv(watcherLv, "Watcher", on, w)...)
	addrLv, addr := style.Good, p.cfg.IP
	if addr == "" {
		addrLv, addr = style.Info, "not set, found by its announcements"
		if partState == watcher.StateNoAddress {
			addrLv = style.Warn
		}
	} else if partState == watcher.StateWrongPrinter {
		addrLv = style.Bad
	}
	out = append(out, m.kv(addrLv, "Address", addr, w)...)
	codeLv, code := style.Warn, "not set"
	switch {
	case p.cfg.AccessCodeFile != "":
		codeLv, code = style.Good, "read from "+style.Home(config.SecretPath(p.cfg.AccessCodeFile))
	case p.cfg.AccessCode != "":
		codeLv, code = style.Good, "set"
	}
	if partState == watcher.StateAccessRefused || partState == watcher.StateNoAccessCode {
		codeLv = style.Bad
	}
	out = append(out, m.kv(codeLv, "Code", "access code "+code, w)...)
	certLv, cert := style.Warn, "not trusted yet"
	switch {
	case p.cfg.CertSHA256 != "":
		certLv, cert = style.Good, "trusted ("+p.cfg.CertSHA256[:min(12, len(p.cfg.CertSHA256))]+"…)"
	case p.cfg.CAFile != "":
		certLv, cert = style.Good, "CA file ("+style.Home(p.cfg.CAFile)+")"
	}
	if partState == watcher.StateCertificateChanged || partState == watcher.StateCAFile {
		certLv = style.Bad
	}
	out = append(out, m.kv(certLv, "Cert", cert, w)...)
	if p.part == nil || len(p.part.Slots) == 0 {
		return out
	}
	out = append(out, "", m.s.Title.Render("Slots"))
	t := tui.Table{Columns: []tui.Column{{Title: "SLOT", Min: 12}, {Title: "STATE", Min: 6},
		{Title: "FILAMENT", Min: 10, Grow: true}, {Title: "COLOUR", Min: 8}, {Title: "LEFT", Min: 4, Right: true, Label: "left"}}, Selected: -1, Inline: true}
	for _, s := range p.part.Slots {
		s.Name, s.Material = termsafe.Text(s.Name), termsafe.Text(s.Material) // the printer's text
		left := ""
		if s.Remaining != nil && *s.Remaining >= 0 {
			left = strconv.Itoa(*s.Remaining) + " %"
		}
		fil := s.Name
		switch {
		case s.Name == "":
			fil = s.Material
		case s.Material != "" && !strings.Contains(s.Name, s.Material):
			fil = s.Material + ", " + s.Name
		}
		t.Rows = append(t.Rows, []string{SlotName(s.Slot), s.State, fil, m.swatch(s.Colour), left})
	}
	return append(out, strings.Split(t.View(m.s, w), "\n")...)
}

// swatch is a filament's colour: a block in that colour (with colour on)
// and its hex; nothing for a colour that is not six hex digits.
func (m Model) swatch(hex string) string {
	if len(hex) != 6 || strings.Trim(hex, "0123456789ABCDEFabcdef") != "" {
		return ""
	}
	if !m.s.Color {
		return "#" + hex
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color("#"+hex)).Render("■") + " #" + hex
}

// siteURL is the website's full print history, or "" when the website of
// a custom server is not known yet.
func siteURL(c config.Config) string {
	site := c.Site
	if site == "" && api.SameServer(c.ServerOrDefault(), config.DefaultServer) {
		site = "https://www.layerdeck.net"
	}
	if site == "" {
		return ""
	}
	return strings.TrimRight(site, "/") + "/prints"
}

// result is a history entry's result: a printer's job result, or for a
// print from the slicer whether it was sent, waits or was refused. An
// item that left the outbox was sent unless the outbox noted it unsent.
func (m Model) result(e history.Entry) (style.Level, string) {
	if e.From == history.FromSlicer {
		for _, it := range m.data.box {
			if it.Name == e.Outbox && e.Outbox != "" {
				if it.Refused {
					return style.Bad, "refused"
				}
				return style.Warn, "waiting"
			}
		}
		switch m.data.notSent[e.Outbox] {
		case "":
		case outbox.NotSentRefused:
			return style.Bad, "refused"
		default:
			return style.Bad, "not sent"
		}
		return style.Good, "sent"
	}
	switch e.Result {
	case "completed":
		return style.Good, e.Result
	case "cancelled":
		return style.Warn, e.Result
	}
	return style.Bad, e.Result
}

func (m Model) historyBody(w int) ([]string, int, func(int) int) {
	head := tui.Wrap("Prints this computer sent or saw, newest first.", w)
	if u := siteURL(m.data.cfg); u != "" {
		head = append(head, tui.Wrap(m.s.Dim.Render("The full history is on the website. o opens it:"), w)...)
		head = append(head, "  "+m.s.Accent.Render(u))
	}
	if m.data.histErr != nil {
		head = append(head, tui.Wrap(m.s.Bad.Render(fmt.Sprintf("The history %s cannot be read (%v). Check that this user can read it.",
			style.Home(history.Path()), m.data.histErr)), w)...)
	}
	head = append(head, "")
	if len(m.data.hist) == 0 {
		return append(head, tui.Wrap(m.s.Dim.Render("No prints yet. A print shows here once the slicer sends one, or a printer this computer follows ends a job."), w)...), 0, nil
	}
	t := tui.Table{Columns: []tui.Column{{Title: "TITLE", Min: 10, Grow: true}, {Title: "PRINTER", Min: 7, Grow: true}, {Title: "DAY", Min: 9},
		{Title: "RESULT", Min: 7}, {Title: "GRAMS", Min: 6, Right: true}}, Selected: m.cursor[tabHistory]}
	for _, e := range m.data.hist {
		lv, res := m.result(e)
		grams := ""
		if e.Grams != nil {
			grams = strconv.FormatFloat(*e.Grams, 'f', 1, 64) + " g"
		}
		t.Rows = append(t.Rows, []string{termsafe.Text(e.Title), termsafe.Text(e.Printer), day(e.At, m.d.Now()), m.s.Tone(lv, res), grams})
	}
	return m.tableBody(w, head, t)
}

// day is an entry's day as a person reads it: today, yesterday, or the
// date.
func day(at string, now time.Time) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	t = t.In(now.Location())
	y1, m1, d1 := t.Date()
	y2, m2, d2 := now.Date()
	switch {
	case y1 == y2 && m1 == m2 && d1 == d2:
		return "today " + t.Format("15:04")
	case t.AddDate(0, 0, 1).Format(time.DateOnly) == now.Format(time.DateOnly):
		return "yesterday"
	}
	return t.Format(time.DateOnly)
}

func (m Model) outboxBody(w int) ([]string, int, func(int) int) {
	o := m.data.st.Outbox
	head := []string{m.s.Mark(outboxLevel(o)) + " " + m.outboxText(o), ""}
	if len(m.data.box) == 0 {
		return append(head, tui.Wrap(m.s.Dim.Render("Nothing waits to be sent."), w)...), 0, nil
	}
	t := tui.Table{Columns: []tui.Column{{Title: "WHAT", Min: 10, Grow: true}, {Title: "STATE", Min: 7}, {Title: "AGE", Min: 5, Label: "saved"},
		{Title: "TRIES", Min: 5, Right: true, Label: "tries"}, {Title: "LAST ERROR", Min: 10, Grow: true}}, Selected: m.cursor[tabOutbox]}
	for _, it := range m.data.box {
		state := m.s.Warn.Render("waiting")
		if it.Refused {
			state = m.s.Bad.Render("refused")
		}
		age := style.Ago(it.Created, m.d.Now())
		if age != "" {
			age += " ago"
		}
		t.Rows = append(t.Rows, []string{it.What, state, age, strconv.Itoa(it.Tries), it.LastError})
	}
	return m.tableBody(w, head, t)
}

// setting is one row of the Settings tab: what it is, its value, and
// what Enter does to it.
type setting struct {
	id, label, value, action string
}

func (m Model) settings() []setting {
	c, st := m.data.cfg, m.data.st
	link := "not linked"
	if st.Token == control.Set {
		link = "linked"
	}
	svc := status.ServiceText(st.Service)
	svcAction := "Enter installs the service, so the daemon runs at login or at boot."
	switch {
	case st.Service.Manager == service.None || st.Service.Manager == "":
		svcAction = "No service manager here: start the daemon at login yourself, with: " + m.d.Command("run")
	case st.Service.State == service.Managed:
		svcAction = "The service is managed outside Layerdeck. Change it there."
	case st.Service.State != service.Missing:
		svcAction = "Enter uninstalls the service, after you confirm."
	}
	previews := "on"
	if c.AMSPreview != nil && !*c.AMSPreview {
		previews = "off"
	}
	auto := "off"
	if c.AutoUpdate != nil && *c.AutoUpdate {
		auto = "on"
	}
	crashes := "off"
	if c.CrashReportsOn() {
		crashes = "on"
	}
	remote := "off"
	if c.RemoteUpdateOn() {
		remote = "on"
	}
	other := map[string]string{"stable": "pre-release", "pre-release": "stable"}[m.channel(c)]
	if other == "" {
		other = "stable"
	}
	onOff := map[string]string{"on": "off", "off": "on"}
	cfgValue := style.Home(st.Config)
	if m.data.readOnly != "" {
		cfgValue += " (read-only)"
	}
	return []setting{
		{"server", "Server", status.Host(st.Server), "Enter links this computer to another server. Its saved items and history for this one are cleared."},
		{"link", "Link", link, "Enter links this computer again, in the browser or with a code."},
		{"unlink", "Unlink", m.s.Dim.Render("revokes this computer's token"), "Enter unlinks this computer and revokes its token, after you confirm."},
		{"service", "Background", svc, svcAction},
		{"auto_update", "Auto-update", auto, "Enter turns auto-update " + onOff[auto] + "."},
		{"channel", "Channel", m.channel(c), "Enter switches to the " + other + " channel."},
		{"ams_preview", "Previews", previews, "Enter turns plate previews " + onOff[previews] + " for every printer."},
		{"crash_reports", "Crash reports", crashes, "Enter turns crash reports " + onOff[crashes] + ". " + hint.CrashReports},
		{"remote_update", "Remote update", remote, remoteHelp[remote] + " " + hint.RemoteUpdate},
		{"listener", "Listener", status.Words(st.Listener.State), "The listener answers the website's Test button. It runs with the daemon."},
		{"config", "Config", cfgValue, "The settings file. " + readOnlyText(m.data.readOnly)},
	}
}

// remoteHelp is the Remote update row's help for its value.
var remoteHelp = map[string]string{
	"on":  "The website can start an update of this computer. Enter turns that off.",
	"off": "Only this computer starts an update. Enter lets the website start one.",
}

func readOnlyText(why string) string {
	if why == "" {
		return "The screen changes it for you."
	}
	return "It is read-only: " + why + "."
}

func (m Model) settingsBody(w int) ([]string, int, func(int) int) {
	rows := m.settings()
	t := tui.Table{Columns: []tui.Column{{Title: "SETTING", Min: 11}, {Title: "VALUE", Min: 28, Grow: true}}, Selected: m.cursor[tabSettings], Inline: true}
	for _, r := range rows {
		t.Rows = append(t.Rows, []string{r.label, r.value})
	}
	lines, focus, hit := m.tableBody(w, nil, t)
	if sel := m.cursor[tabSettings]; sel < len(rows) {
		lines = append(lines, "")
		lines = append(lines, tui.Wrap(m.s.Dim.Render(rows[sel].action), w)...)
	}
	return lines, focus, hit
}

// The flat slot numbers a Bambu printer reports: four per AMS unit from
// 0, one per AMS HT from 16, the external holders from 254.
const (
	slotsPerUnit  = 4
	htFirstSlot   = 16
	externalFirst = 254
)

// SlotName is a slot as the website names it (amsSlotLabel in the web's
// lib/slots.ts): "AMS 1 slot 2", "AMS HT 1", "External spool". Every
// Bambu model takes chained AMS units (hardware.yaml gives each more than
// eight slots), so the names are always the chained ones.
func SlotName(slot int) string {
	switch {
	case slot == externalFirst:
		return "External spool"
	case slot == externalFirst+1:
		return "External spool 2"
	case slot > externalFirst+1:
		return "Feeder slot " + strconv.Itoa(slot-externalFirst-1)
	case slot >= htFirstSlot:
		return "AMS HT " + strconv.Itoa(slot-htFirstSlot+1)
	case slot < 0:
		return "Slot " + strconv.Itoa(slot)
	}
	return "AMS " + strconv.Itoa(slot/slotsPerUnit+1) + " slot " + strconv.Itoa(slot%slotsPerUnit+1)
}
