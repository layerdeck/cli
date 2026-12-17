package setup

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/tui"
)

// View draws the wizard in the alternate screen.
func (m Model) View() tea.View {
	v := tea.NewView(m.Render())
	v.AltScreen = true
	v.WindowTitle = "Layerdeck setup"
	return v
}

// Render is the wizard as text, for View and for tests.
func (m Model) Render() string {
	w, h := max(m.width, 20), max(m.height, 8)
	header := m.s.Title.Render("Layerdeck setup") + " " + m.s.Dim.Render(m.d.Version)
	if ansi.StringWidth(header) > w {
		header = m.s.Title.Render("Layerdeck setup")
	}
	bar := m.tabs.View(m.s, w)
	top := 1 + strings.Count(bar, "\n") + 1 + 1
	body, start, foot := m.layout(w, h, top)
	body = body[start:min(len(body), start+max(1, h-top-len(foot)))]
	var b strings.Builder
	b.WriteString(tui.Fit(header, w) + "\n" + bar + "\n\n")
	for _, l := range body {
		b.WriteString(tui.Fit(l, w) + "\n")
	}
	if pad := h - top - len(body) - len(foot); pad > 0 {
		b.WriteString(strings.Repeat("\n", pad))
	}
	b.WriteString(strings.Join(foot, "\n"))
	return b.String()
}

// layout is the body, the first body line shown, and the footer. A list
// keeps its selected row in sight; any other view scrolls by m.scroll,
// and says so in the key help when it does not fit.
func (m Model) layout(w, h, top int) (body []string, start int, foot []string) {
	body, focus := m.body(w)
	foot = m.footer(w, false)
	room := max(1, h-top-len(foot))
	if len(body) <= room {
		return body, 0, foot
	}
	if focus >= 0 {
		return body, max(0, min(focus-room+1, len(body)-room)), foot
	}
	foot = m.footer(w, true)
	room = max(1, h-top-len(foot))
	return body, max(0, min(m.scroll, len(body)-room)), foot
}

// maxScroll is how far the view scrolls at most.
func (m Model) maxScroll() int {
	w, h := max(m.width, 20), max(m.height, 8)
	top := 1 + strings.Count(m.tabs.View(m.s, w), "\n") + 1 + 1
	body, _, foot := m.layout(w, h, top)
	return max(0, len(body)-max(1, h-top-len(foot)))
}

func (m Model) footer(w int, scrolls bool) []string {
	var out []string
	switch {
	case m.prompt != nil:
		out = append(out, tui.Wrap(m.prompt.view(m.s), w)...)
	case m.ask != nil:
		out = append(out, tui.Wrap(m.s.Warn.Render(m.ask.question), w)...)
	case m.busy != "":
		out = append(out, tui.Wrap(m.s.Dim.Render(m.busy), w)...)
	case m.note != "":
		out = append(out, tui.Wrap(m.s.Tone(m.noteLv, m.note), w)...)
	}
	keys := m.keys()
	if scrolls && m.prompt == nil && m.ask == nil {
		keys = append([]tui.Key{{Keys: "↑↓", Help: "scroll"}}, keys...)
	}
	return append(out, strings.Split(tui.Help(m.s, w, keys...), "\n")...)
}

func (m Model) keys() []tui.Key {
	switch {
	case m.prompt != nil:
		return []tui.Key{{Keys: "enter", Help: "save"}, {Keys: "esc", Help: "cancel"}}
	case m.ask != nil:
		return []tui.Key{{Keys: "y", Help: "yes"}, {Keys: "n", Help: "no"}}
	}
	skip := tui.Key{Keys: "s", Help: "skip"}
	steps := tui.Key{Keys: "1-6", Help: "step"}
	quit := tui.Key{Keys: "q", Help: "quit"}
	var ks []tui.Key
	switch m.tabs.Active {
	case StepAccount:
		switch {
		case m.link != nil:
			return []tui.Key{{Keys: "esc", Help: "stop linking"}, quit}
		case m.st.Account.Linked() || (m.st.Account.Err != "" && m.st.Account.TokenSet):
			ks = append(ks, tui.Key{Keys: "enter", Help: "next"}, tui.Key{Keys: "r", Help: "link again"})
		default:
			ks = append(ks, tui.Key{Keys: "enter", Help: "link"})
		}
		ks = append(ks, tui.Key{Keys: "e", Help: "other server"}, skip)
	case StepPrinters:
		if m.detail >= 0 {
			ks = append(ks, tui.Key{Keys: "enter", Help: "check again"}, tui.Key{Keys: "c", Help: "access code"}, tui.Key{Keys: "a", Help: "address"})
			if mqtt, ftps := m.st.Printers.Rows[m.detail].Trusts(); mqtt == TrustChanged || ftps == TrustChanged || mqtt == TrustNew || ftps == TrustNew {
				ks = append(ks, tui.Key{Keys: "t", Help: "trust"})
			}
			return append(ks, tui.Key{Keys: "esc", Help: "back"}, quit)
		}
		ks = append(ks, tui.Key{Keys: "enter", Help: "set up"}, tui.Key{Keys: "space", Help: "choose"}, tui.Key{Keys: "a", Help: "address"},
			tui.Key{Keys: "l", Help: "look again"}, tui.Key{Keys: "n", Help: "next"}, skip)
	case StepBackground, StepUpdates:
		ks = append(ks, tui.Key{Keys: "space", Help: "change"}, tui.Key{Keys: "enter", Help: "next"}, skip)
	case StepSlicer:
		ks = append(ks, tui.Key{Keys: "c", Help: "copy the line"}, tui.Key{Keys: "enter", Help: "next"}, skip)
	case StepApply:
		switch {
		case m.applying:
			return []tui.Key{{Keys: "s", Help: "skip the wait"}}
		case m.applied:
			ks = append(ks, tui.Key{Keys: "enter", Help: "apply again"})
		default:
			ks = append(ks, tui.Key{Keys: "enter", Help: "apply"})
		}
	}
	return append(ks, steps, quit)
}

// kv is a labelled line: a mark, the label, and text wrapped under
// itself.
// A label longer than the column (a printer's name) gets a line of its
// own.
func (m Model) kv(lv style.Level, label, text string, w int) []string {
	lines := tui.Wrap(text, max(10, w-indent))
	pad := strings.Repeat(" ", indent)
	var out []string
	if ansi.StringWidth(label) > indent-3 {
		out = append(out, m.s.Mark(lv)+" "+label)
		for _, l := range lines {
			out = append(out, pad+l)
		}
		return out
	}
	out = append(out, m.s.Mark(lv)+" "+style.Pad(label, indent-3)+" "+lines[0])
	for _, l := range lines[1:] {
		out = append(out, pad+l)
	}
	return out
}

// indent is where a kv line's text starts.
const indent = 14

// para is text wrapped to w, each line after indent.
func para(text string, w int, indent string) []string {
	var out []string
	for _, l := range tui.Wrap(text, max(10, w-ansi.StringWidth(indent))) {
		out = append(out, indent+l)
	}
	return out
}

// checkLines is a list of checks: each with its mark, its detail, its
// fix and its lines.
func (m Model) checkLines(checks []Check, w int) []string {
	var out []string
	for _, c := range checks {
		out = append(out, m.kv(c.Level, c.Name, m.s.Tone(c.Level, c.Detail), w)...)
		if c.Fix != "" {
			out = append(out, para(m.s.Accent.Render("fix ")+c.Fix, w, strings.Repeat(" ", indent))...)
		}
		for _, l := range c.Lines {
			out = append(out, para(m.s.Dim.Render(l), w, strings.Repeat(" ", indent+2))...)
		}
	}
	return out
}

// body is the active step's lines and the line to keep in sight.
func (m Model) body(w int) ([]string, int) {
	if !m.loaded {
		return []string{m.s.Dim.Render("Reading the settings…")}, -1
	}
	switch m.tabs.Active {
	case StepAccount:
		return m.accountBody(w), -1
	case StepPrinters:
		if m.detail >= 0 {
			return m.printerBody(w), -1
		}
		return m.printersBody(w)
	case StepBackground:
		return m.backgroundBody(w)
	case StepSlicer:
		return m.slicerBody(w), -1
	case StepUpdates:
		return m.updatesBody(w)
	}
	return m.applyBody(w), -1
}

func (m Model) title(text string, w int) []string {
	out := []string{m.s.Title.Render(text)}
	if m.st.Skip[m.tabs.Active] && m.tabs.Active < StepApply {
		out = append(out, para(m.s.Dim.Render("Skipped: apply leaves this as it is. Enter does it after all."), w, "")...)
	}
	return out
}

func (m Model) accountBody(w int) []string {
	out := m.title("Server and account", w)
	if notice := screen.Untested(m.d.GOOS, m.d.Tested); notice != "" {
		out = append(out, m.kv(style.Warn, "Platform", notice, w)...)
	}
	a := m.st.Account
	out = append(out, m.kv(style.Info, "Server", status.Host(m.st.Cfg.ServerOrDefault()), w)...)
	switch {
	case m.checking:
		out = append(out, m.kv(style.Info, "Account", m.s.Dim.Render("asking the server…"), w)...)
	case a.Linked():
		out = append(out, m.kv(style.Good, "Account", a.Me.Text(), w)...)
	case a.Rejected:
		out = append(out, m.kv(style.Bad, "Account", m.s.Bad.Render(a.Problem()), w)...)
	case a.TokenErr != "":
		out = append(out, m.kv(style.Bad, "Account", m.s.Bad.Render(a.TokenErr), w)...)
	case a.Err != "" && a.TokenSet:
		out = append(out, m.kv(style.Warn, "Account", "linked, but not checked: "+a.Err, w)...)
	default:
		out = append(out, m.kv(style.Warn, "Account", "not linked yet", w)...)
	}
	out = append(out, "")
	if l := m.link; l != nil {
		out = append(out, m.s.Title.Render("Approve this computer"))
		out = append(out, m.kv(style.Info, "Open", m.s.Accent.Render(l.url), w)...)
		out = append(out, m.kv(style.Info, "Code", m.s.Title.Render(l.pending.Code), w)...)
		how := "Sign in to Layerdeck there, on any device, and check that it shows this code. Or scan:"
		if l.opened {
			how = "It opened in your browser. Sign in there and check that it shows this code. Or scan:"
		}
		out = append(out, para(how, w, "")...)
		for _, q := range l.qr {
			out = append(out, "  "+q)
		}
		return append(out, para(m.s.Dim.Render(fmt.Sprintf("Waiting for approval, asking every %d seconds.", int(ClaimEvery.Seconds()))), w, "")...)
	}
	switch {
	case m.checking:
	case a.Linked():
		out = append(out, para("This computer is linked. Enter goes on, r links it to another account, e to another server.", w, "")...)
	case a.Rejected:
		out = append(out, para("Enter links it again: you approve a code on the website.", w, "")...)
	case a.Err != "" && a.TokenSet:
		out = append(out, para("Enter goes on with the token as it is. r links again.", w, "")...)
	default:
		out = append(out, para("Enter links this computer to your account: you approve a code on the website, where you are signed in.", w, "")...)
	}
	return out
}

// rowState is how a printer row stands, in a few words.
func (m Model) rowState(p Printer) (style.Level, string) {
	switch {
	case !p.Supported && p.OnAccount && p.Family != "" && p.Family != "bambu":
		return style.Info, "not supported yet (" + p.Family + ")"
	case !p.Supported:
		return style.Warn, "no serial on your account"
	case !p.OnAccount:
		return style.Warn, "heard, not on your account"
	case len(p.Checks) > 0 && Failed(p.Checks):
		return style.Bad, "a check failed"
	case len(p.Checks) > 0:
		return style.Good, "checked"
	case p.Heard:
		return style.Info, "heard"
	case p.Address != "":
		return style.Warn, "not heard"
	}
	return style.Warn, "not heard, enter its address"
}

// rowHelp says what a row needs.
func (m Model) rowHelp(p Printer) string {
	add := m.st.sitePage("/workshop/printers", "Printers")
	switch {
	case !p.Supported && p.OnAccount && p.Family != "" && p.Family != "bambu":
		return p.Label() + " is a " + p.Family + " printer. This client follows Bambu Lab printers only so far."
	case !p.Supported:
		return p.Label() + " has no serial on your account. Add it at " + add + ", then press l."
	case !p.OnAccount:
		return p.Label() + " (" + p.Serial + ") is on this network but not on your account. Add it at " + add + ", then press l."
	case p.Address == "":
		return "It did not announce itself here. Press a to type its address (its screen shows it in the network settings)."
	}
	return "Enter checks it: its ports, its certificate and its access code."
}

func (m Model) printersBody(w int) ([]string, int) {
	out := m.title("Printers", w)
	ps := m.st.Printers
	if m.looking || !ps.Looked {
		return append(out, para(m.s.Dim.Render(fmt.Sprintf("Looking for printers on this network (%d s) and on your account…", int(DiscoverFor.Seconds()))), w, "")...), 0
	}
	for _, e := range []string{ps.RemoteErr, ps.FoundErr} {
		if e != "" {
			out = append(out, para(m.s.Warn.Render(e), w, "")...)
		}
	}
	if len(ps.Rows) == 0 {
		return append(out, para("No printers on your account and none heard here. Add one at "+m.st.sitePage("/workshop/printers", "Printers")+", then press l.", w, "")...), 0
	}
	out = append(out, para(m.s.Dim.Render("Choose the printers this computer follows. Enter sets one up."), w, "")...)
	t := tui.Table{Columns: []tui.Column{{Title: "    PRINTER", Min: 12, Grow: true}, {Title: "MODEL", Min: 5},
		{Title: "ADDRESS", Min: 9, Label: "at"}, {Title: "STATE", Min: 10, Grow: true}}, Selected: m.cursor[StepPrinters]}
	for _, p := range ps.Rows {
		lv, state := m.rowState(p)
		t.Rows = append(t.Rows, []string{box(p.Chosen && p.Supported && p.OnAccount) + " " + p.Label(), p.Model, p.Address, m.s.Tone(lv, state)})
	}
	lines, focus := t.Lines(m.s, w)
	off := len(out)
	out = append(out, lines...)
	if sel := m.cursor[StepPrinters]; sel < len(ps.Rows) {
		out = append(out, "")
		out = append(out, para(m.s.Dim.Render(m.rowHelp(ps.Rows[sel])), w, "")...)
	}
	return out, focus + off
}

func (m Model) printerBody(w int) []string {
	p := m.st.Printers.Rows[m.detail]
	head := m.s.Title.Render(p.Label()) + "  " + m.s.Dim.Render(p.Serial)
	if p.Model != "" {
		head += m.s.Dim.Render(", " + p.Model)
	}
	out := []string{head}
	addrLv, addr := style.Good, p.Address
	if addr == "" {
		addrLv, addr = style.Warn, "not known: a types it"
	}
	out = append(out, m.kv(addrLv, "Address", addr, w)...)
	codeLv, code := style.Warn, "not set: c types it"
	switch {
	case p.CodeFile != "":
		codeLv, code = style.Good, "read from "+p.CodeFile
	case p.Code != "":
		codeLv, code = style.Good, "typed in (saved on apply)"
	case p.HasCode():
		codeLv, code = style.Good, "set"
	}
	out = append(out, m.kv(codeLv, "Code", code, w)...)
	if len(p.Checks) == 0 {
		return append(out, "", m.s.Dim.Render("Not checked yet."))
	}
	out = append(out, "", m.s.Title.Render("Checks"))
	return append(out, m.checkLines(p.Checks, w)...)
}

func (m Model) serviceText() (style.Level, string) {
	svc := m.statusOf()
	lv := style.Info
	if svc.Running {
		lv = style.Good
	}
	switch {
	case svc.Manager == "" || svc.Manager == service.None:
		return style.Warn, "No service manager here: start the daemon yourself with: " + m.d.Command("run")
	case svc.State == service.Managed:
		return lv, status.ServiceText(svc) + ". It is managed outside Layerdeck (" + style.Home(svc.Path) +
			"): init leaves it as it is, shows the lines to put in it, and restarts it when it runs this layerdeck."
	}
	return lv, status.ServiceText(svc)
}

func (m Model) backgroundBody(w int) ([]string, int) {
	out := m.title("Background", w)
	out = append(out, para("The daemon follows your printers and answers the website's Test button. It runs as your own user.", w, "")...)
	lv, text := m.serviceText()
	out = append(out, m.kv(lv, "Service", text, w)...)
	out = append(out, "")
	var rows []string
	for _, r := range m.backgroundRows() {
		switch r {
		case "install":
			rows = append(rows, box(m.st.Background.Install)+" Run the daemon in the background, from login")
		case "linger":
			rows = append(rows, box(m.st.Background.Linger)+" Keep it running while you are logged out (at boot)")
		}
	}
	lines, focus := m.choices(rows, m.cursor[StepBackground], w)
	off := len(out)
	out = append(out, lines...)
	return out, focus + off
}

// choices is a list of choices, the selected one marked ▸ and
// highlighted across the width, each wrapped under its own text.
func (m Model) choices(rows []string, sel, w int) ([]string, int) {
	var out []string
	focus := 0
	for i, r := range rows {
		prefix := "  "
		if i == sel {
			prefix, focus = "▸ ", len(out)
		}
		for j, l := range tui.Wrap(r, max(10, w-6)) {
			line := prefix + l
			if j > 0 {
				line = "      " + l
			}
			if i == sel {
				line = m.s.Selected.Render(line + strings.Repeat(" ", max(0, w-ansi.StringWidth(line))))
			}
			out = append(out, line)
		}
	}
	return out, focus
}

func box(on bool) string {
	if on {
		return "[x]"
	}
	return "[ ]"
}

func (m Model) slicerBody(w int) []string {
	out := m.title("Slicer hook", w)
	out = append(out, para("Your slicer runs this line after each slice, so Layerdeck records the print. Put it in the slicer's post-processing scripts:", w, "")...)
	out = append(out, "")
	out = append(out, para(m.s.Accent.Render(m.d.Command()), w, "  ")...)
	out = append(out, "")
	if len(m.st.Slicers) == 0 {
		out = append(out, para("No Bambu Studio, OrcaSlicer or PrusaSlicer settings found on this computer. Where the line goes:", w, "")...)
		for _, k := range slicerKinds {
			out = append(out, m.kv(style.Info, k.name, k.menu, w)...)
		}
	} else {
		out = append(out, m.s.Title.Render("Found here"))
		for _, s := range m.st.Slicers {
			lv, has := style.Warn, "not in a preset yet"
			switch {
			case s.Hooked == 1:
				lv, has = style.Good, "in 1 preset already"
			case s.Hooked > 1:
				lv, has = style.Good, "in "+strconv.Itoa(s.Hooked)+" presets already"
			}
			out = append(out, m.kv(lv, s.Name, m.s.Tone(lv, has)+m.s.Dim.Render(", ")+s.Menu, w)...)
		}
	}
	out = append(out, "")
	return append(out, para(m.s.Dim.Render("Layerdeck never changes a slicer's files."), w, "")...)
}

func (m Model) updatesBody(w int) ([]string, int) {
	out := m.title("Updates", w)
	u := m.st.Updates
	auto := "off"
	if u.Auto {
		auto = "on"
	}
	t := tui.Table{Columns: []tui.Column{{Title: "SETTING", Min: 12}, {Title: "VALUE", Min: 10, Grow: true}}, Selected: m.cursor[StepUpdates], Inline: true}
	crashes := "no, send none"
	if u.Crashes {
		crashes = "yes, send them"
	}
	remote := "no, only from here"
	if u.Remote {
		remote = "yes, the website can start one"
	}
	t.Rows = [][]string{{"Auto-update", auto}, {"Channel", u.Channel}, {"Crash reports", crashes}, {"Remote update", remote}}
	lines, focus := t.Lines(m.s, w)
	off := len(out)
	out = append(out, lines...)
	out = append(out, "")
	help := "With auto-update on, the daemon installs a new signed release of its channel by itself, at most every 6 hours, never in the middle of sending a print."
	switch m.cursor[StepUpdates] {
	case 1:
		help = "Stable gets tested releases. Pre-release gets new ones first, and they may have problems."
	case 2:
		help = "Crash reports are on. Space turns them off. " + hint.CrashReports
		if !u.Crashes {
			help = "Crash reports are off. Space turns them on. " + hint.CrashReports
		}
	case 3:
		help = "The website can start an update of this computer. Space turns that off. " + hint.RemoteUpdate
		if !u.Remote {
			help = "Only this computer starts an update. Space lets the website start one. " + hint.RemoteUpdate
		}
	}
	out = append(out, para(m.s.Dim.Render(help), w, "")...)
	return out, focus + off
}

// summary is one line per step: what apply does with it.
func (m Model) summary(w int) []string {
	st := m.st
	var out []string
	line := func(step int, lv style.Level, text string) {
		if st.Skip[step] {
			lv, text = style.Info, m.s.Dim.Render("skipped")
		}
		out = append(out, m.kv(lv, StepNames[step], text, w)...)
	}
	switch a := st.Account; {
	case a.Linked():
		line(StepAccount, style.Good, a.Me.Text())
	case a.Rejected:
		line(StepAccount, style.Bad, "not linked: link again on step 1")
	case a.TokenSet:
		line(StepAccount, style.Warn, "linked, not checked")
	default:
		line(StepAccount, style.Bad, "not linked: nothing reaches your account")
	}
	var names []string
	anyFailed := false
	for _, p := range st.chosen() {
		mark := ""
		switch {
		case len(p.Checks) == 0:
			mark = " (not checked)"
		case Failed(p.Checks):
			mark = " (a check failed)"
			anyFailed = true
		}
		names = append(names, p.Label()+mark)
	}
	switch {
	case !st.Printers.Looked:
		line(StepPrinters, style.Info, "not looked at: the config's printers stay as they are")
	case len(names) == 0:
		line(StepPrinters, style.Warn, "none chosen")
	case anyFailed:
		line(StepPrinters, style.Warn, strings.Join(names, ", "))
	default:
		line(StepPrinters, style.Good, strings.Join(names, ", "))
	}
	bg := "do not install the service"
	if st.Background.Install {
		bg = "install the service"
		if st.Background.Linger && m.d.GOOS == "linux" {
			bg += ", running while logged out"
		}
	}
	line(StepBackground, style.Info, bg)
	line(StepSlicer, style.Info, "the line is shown on step 4, nothing to apply")
	auto := "off"
	if st.Updates.Auto {
		auto = "on"
	}
	crashes := "off"
	if st.Updates.Crashes {
		crashes = "on"
	}
	remote := "off"
	if st.Updates.Remote {
		remote = "on"
	}
	line(StepUpdates, style.Info, "auto-update "+auto+", "+st.Updates.Channel+" channel, crash reports "+crashes+", remote update "+remote)
	cfg := "saved to the config"
	if st.ReadOnly != "" {
		cfg = "the config is read-only (" + st.ReadOnly + "): apply shows the lines to put in it"
	}
	out = append(out, m.kv(style.Info, "Config", cfg, w)...)
	return out
}

func (m Model) applyBody(w int) []string {
	out := []string{m.s.Title.Render("Summary")}
	out = append(out, m.summary(w)...)
	out = append(out, "")
	if m.steps == nil {
		return append(out, para("Enter applies these: it writes the config, installs the service, starts the daemon, waits for each printer to connect and for a Test from the website. A step that fails says its fix and leaves the others in place.", w, "")...)
	}
	out = append(out, m.s.Title.Render("Apply"))
	for i, step := range m.steps {
		switch {
		case m.results[i] != nil:
			out = append(out, m.checkLines(m.results[i], w)...)
		case m.applying && (i == 0 || m.results[i-1] != nil):
			text := step.Doing
			if step.Name == "Test" && m.waits.Test > 0 {
				text = "Press Test on " + m.st.TestPage() + ". Waiting for the daemon to answer it. s skips the wait."
			}
			out = append(out, m.kv(style.Info, step.Name, m.s.Dim.Render(text), w)...)
		}
	}
	if m.applied {
		out = append(out, "")
		text := "Done. q quits. 1-5 change a step, then apply again."
		for _, r := range m.results {
			if Failed(r) {
				text = "Done, with a step that failed: its fix is above. 1-5 change a step, then apply again."
			}
		}
		out = append(out, para(text, w, "")...)
	}
	return out
}
