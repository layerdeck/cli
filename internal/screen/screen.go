// Package screen is the status and settings screen: `layerdeck` with no
// arguments, in a terminal. Its tabs are Overview, Printers, History,
// Outbox and Settings. It reads the daemon's report every 2 s over the
// control socket and, with no daemon running, what the config and the
// state folder say. It asks the website for each channel's newest release
// when it opens and then every update.LookFor, in the background. Every change it makes goes through config.Update and
// a config.reload, so it applies at once; a read-only config gets the
// lines to change instead. Commands that need the terminal (link, the
// service, trusting a certificate) run with the terminal handed over.
//
// Nothing it shows can hold a token or an access code: secrets show only
// as set or not set, and an access code typed in is drawn as dots.
package screen

import (
	"context"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/tui"
	"github.com/layerdeck/cli/internal/update"
)

// Refresh is how often the screen asks the daemon again.
const Refresh = 2 * time.Second

// Tested is the platforms tested on a real machine; the others get the
// untested notice on the Overview. Part 3b reads it from the manifest.
var Tested = []string{"linux", "darwin"}

// The tabs, in order.
const (
	tabOverview = iota
	tabPrinters
	tabHistory
	tabOutbox
	tabSettings
)

var tabNames = []string{"Overview", "Printers", "History", "Outbox", "Settings"}

// Item is one outbox item as the Outbox tab lists it. Name is its file
// name; Refused is set for an item in rejected/.
type Item struct {
	Name      string
	Kind      string
	What      string
	Created   string // RFC 3339
	Tries     int
	LastError string
	Refused   bool
}

// Deps is everything the screen reads and does, so tests can stand in
// for the daemon, the config and the state folder.
type Deps struct {
	// Status is the daemon's report, or one built from the config when no
	// daemon answers (status.Collect).
	Status func(ctx context.Context) control.Status
	// Config is the config, read only (config.LoadReadOnly), and ReadOnly
	// says why it must not be written, "" when it may be.
	Config   func() (config.Config, error)
	ReadOnly func() string
	// Update changes the config under its lock (config.Update).
	Update func(change func(c *config.Config) (bool, error)) error
	// Reload asks the daemon to read the config now (control.Reload); Poke
	// asks it to send the outbox now (control.Poke). Both wrap
	// control.ErrNoDaemon when none runs.
	Reload func(ctx context.Context) error
	Poke   func(ctx context.Context) error
	// Flush sends the outbox from this process, when no daemon runs, and
	// says what happened in a sentence.
	Flush func(ctx context.Context) string
	// History is the local history, newest first; Outbox the waiting and
	// refused items; NotSent the items that left the outbox unsent, by
	// file name, with why (outbox.Store.NotSent).
	History func() ([]history.Entry, error)
	Outbox  func() []Item
	NotSent func() map[string]string
	// Requeue puts a refused item back in the queue; ClearRejected deletes
	// every refused item.
	Requeue       func(name string) error
	ClearRejected func() (int, error)
	// Command is a command for a person to type (hint.Command); Argv the
	// same as words to run (hint.Argv).
	Command func(words ...string) string
	Argv    func(words ...string) []string
	// Exec runs a command with the terminal handed over; nil runs Argv's
	// program. Tests replace it.
	Exec func(words []string) tea.Cmd
	// Open opens an address in a browser and says whether it could (never
	// over SSH).
	Open func(url string) bool
	// Account is the linked account as last read from the server
	// (me.Cached), and false when it is not known; RefreshAccount reads it
	// again when that is due (me.Refresher) and says whether it asked. Both
	// may be nil.
	Account        func() (me.Account, bool)
	RefreshAccount func(ctx context.Context) bool
	// LookReleases asks the website for each channel's newest release
	// (update.Look) and saves it for status, and says false when it could
	// not ask (the config cannot be read). The screen asks when it opens,
	// then once the last look is update.LookFor old, never two at once.
	// May be nil.
	LookReleases func(ctx context.Context) (update.Looks, bool)
	// Now is the clock; GOOS the platform; Version this binary's.
	Now     func() time.Time
	GOOS    string
	Version string
}

// Model is the screen.
type Model struct {
	d      Deps
	s      tui.Styles
	width  int
	height int
	tabs   tui.Tabs
	data   data
	loaded bool
	cursor [5]int
	// detail is the serial of the printer open on the Printers tab, "" for
	// the list. detailScroll is the first line shown of its details.
	detail       string
	detailScroll int
	prompt       *prompt
	ask          *confirm
	note         string
	noteLv       style.Level
	// looking says a look at the channels is under way; asked is when the
	// last one began.
	looking bool
	asked   time.Time
	// looks is the screen's own last look, shown over the status's (which
	// it may not have saved); nil before the first.
	looks *update.Looks
}

// data is one look at the daemon, the config and the state folder.
type data struct {
	st       control.Status
	cfg      config.Config
	cfgErr   error
	readOnly string
	hist     []history.Entry
	histErr  error
	box      []Item
	notSent  map[string]string
	account  *me.Account
}

// New is the screen with deps, drawn with colour or without.
func New(d Deps, color bool) Model {
	if d.Now == nil {
		d.Now = time.Now
	}
	m := Model{d: d, s: tui.NewStyles(color), tabs: tui.Tabs{Names: tabNames}, width: 80, height: 24}
	if d.LookReleases != nil {
		m.looking, m.asked = true, d.Now() // Init asks
	}
	return m
}

// Messages.
type (
	// dataMsg is a look; chained says it came from the refresh timer,
	// which then sets the next one.
	dataMsg struct {
		data
		chained bool
	}
	tickMsg struct{}
	// accountMsg says the account was read again: the screen looks again.
	accountMsg struct{}
	// releasesMsg is what the website said of the channels.
	releasesMsg struct {
		looks update.Looks
		ok    bool
	}
	// noteMsg is an action's result for the note line; the screen looks
	// again at once.
	noteMsg struct {
		text  string
		level style.Level
	}
)

// Init looks at once, then every Refresh, and reads the account again
// when that is due, beside the look: it never holds the screen. It asks
// the website about the channels at once too, in the background.
func (m Model) Init() tea.Cmd {
	return tea.Batch(m.fetch(true), m.refreshAccount(), m.askReleases())
}

// askReleases asks the website about the channels in the background.
func (m Model) askReleases() tea.Cmd {
	if m.d.LookReleases == nil {
		return nil
	}
	look := m.d.LookReleases
	return func() tea.Msg {
		l, ok := look(context.Background())
		return releasesMsg{looks: l, ok: ok}
	}
}

// releasesDue says whether the last look at the channels is old enough
// to ask the website again, with none under way. The screen's own last
// ask counts too, so a look that could not be saved is not asked again
// at every refresh.
func (m Model) releasesDue() bool {
	now := m.d.Now()
	if m.looking || m.d.LookReleases == nil || !m.loaded || (now.Sub(m.asked) < update.LookFor && !now.Before(m.asked)) {
		return false
	}
	site, _ := update.Site(m.data.cfg)
	u := m.updateStatus()
	return update.Due(update.Looks{Site: u.Site, Channels: u.Channels}, site, now)
}

// refreshAccount reads the account in the background when it is due.
func (m Model) refreshAccount() tea.Cmd {
	if m.d.RefreshAccount == nil {
		return nil
	}
	refresh := m.d.RefreshAccount
	return func() tea.Msg {
		if refresh(context.Background()) {
			return accountMsg{}
		}
		return nil
	}
}

func (m Model) fetch(chained bool) tea.Cmd {
	d := m.d
	return func() tea.Msg {
		var x data
		x.st = d.Status(context.Background())
		x.cfg, x.cfgErr = d.Config()
		x.readOnly = d.ReadOnly()
		x.hist, x.histErr = d.History()
		x.box = d.Outbox()
		if d.NotSent != nil {
			x.notSent = d.NotSent()
		}
		if d.Account != nil {
			if a, ok := d.Account(); ok {
				x.account = &a
			}
		}
		return dataMsg{data: x, chained: chained}
	}
}

func tick() tea.Cmd {
	return tea.Tick(Refresh, func(time.Time) tea.Msg { return tickMsg{} })
}

func note(level style.Level, text string) tea.Cmd {
	return func() tea.Msg { return noteMsg{text: text, level: level} }
}

// Update handles one message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case dataMsg:
		m.data, m.loaded = msg.data, true
		m.clamp()
		var look tea.Cmd
		if m.releasesDue() {
			m.looking, m.asked, look = true, m.d.Now(), m.askReleases()
		}
		if msg.chained {
			return m, tea.Batch(tick(), look)
		}
		return m, look
	case tickMsg:
		return m, tea.Batch(m.fetch(true), m.refreshAccount())
	case accountMsg:
		return m, m.fetch(false)
	case releasesMsg:
		m.looking = false
		if msg.ok {
			m.looks = &msg.looks
		}
	case noteMsg:
		m.note, m.noteLv = msg.text, msg.level
		return m, m.fetch(false)
	case tea.PasteMsg:
		if m.prompt != nil {
			m.prompt.value += oneLine(msg.Content)
		}
	case tea.KeyPressMsg:
		return m.key(msg)
	case tea.MouseClickMsg:
		return m.click(msg.Mouse())
	case tea.MouseWheelMsg:
		switch msg.Mouse().Button {
		case tea.MouseWheelUp:
			m.move(-1)
		case tea.MouseWheelDown:
			m.move(1)
		}
	}
	return m, nil
}

// oneLine is pasted text without its line breaks.
func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", " ")), " ")
}

// scrollable is whether the active view scrolls by line rather than
// moving a row cursor: the overview, or an open printer's details.
func (m Model) scrollable() bool {
	return m.tabs.Active == tabOverview || (m.tabs.Active == tabPrinters && m.detail != "")
}

// listRows is how many rows the active list tab has; 0 for non-list views.
func (m Model) listRows() int {
	switch m.tabs.Active {
	case tabPrinters:
		if m.detail != "" {
			return 0
		}
		return len(m.printers())
	case tabHistory:
		return len(m.data.hist)
	case tabOutbox:
		return len(m.data.box)
	case tabSettings:
		return len(m.settings())
	}
	return 0
}

// rows is how many cursor or scroll positions the active view has.
func (m Model) rows() int {
	switch m.tabs.Active {
	case tabOverview:
		// The overview scrolls by line, until its last line shows.
		f := m.frame()
		return max(1, len(m.overview(max(m.width, 20)))-len(f.body)+1)
	case tabPrinters:
		if m.detail != "" {
			f := m.frame()
			return max(1, len(m.printerDetail(max(m.width, 20)))-len(f.body)+1)
		}
	}
	return m.listRows()
}

func (m *Model) clamp() {
	if m.detail != "" && !slices.ContainsFunc(m.printers(), func(p printerRow) bool { return p.serial == m.detail }) {
		m.detail, m.detailScroll = "", 0
	}
	for i := range m.cursor {
		saved := m.tabs.Active
		m.tabs.Active = i
		var n int
		switch i {
		case tabOverview:
			n = m.rows()
		case tabPrinters:
			n = len(m.printers())
		default:
			n = m.listRows()
		}
		m.tabs.Active = saved
		m.cursor[i] = max(0, min(m.cursor[i], n-1))
	}
	if m.detail != "" {
		saved := m.tabs.Active
		m.tabs.Active = tabPrinters
		n := m.rows()
		m.tabs.Active = saved
		m.detailScroll = max(0, min(m.detailScroll, n-1))
	}
}

func (m *Model) move(by int) {
	if m.tabs.Active == tabPrinters && m.detail != "" {
		n := m.rows()
		m.detailScroll = max(0, min(m.detailScroll+by, n-1))
		return
	}
	n := m.rows()
	if n == 0 {
		return
	}
	m.cursor[m.tabs.Active] = max(0, min(m.cursor[m.tabs.Active]+by, n-1))
}

func (m *Model) switchTab(i int) {
	m.tabs.Active = i
	m.detail, m.detailScroll = "", 0
	m.note = ""
}

// key handles a key press: a prompt or a question first, then the keys
// every tab has, then the active tab's.
func (m Model) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := k.String()
	if m.prompt != nil {
		return m.promptKey(k)
	}
	if m.ask != nil {
		switch key {
		case "y", "Y", "enter":
			ask := m.ask
			m.ask = nil
			m.note = ""
			return m, ask.yes(&m)
		case "n", "N", "esc", "ctrl+c", "q":
			m.ask = nil
			m.note = ""
		}
		return m, nil
	}
	switch key {
	case "ctrl+c", "q":
		return m, tea.Quit
	case "tab", "right", "l":
		m.switchTab((m.tabs.Active + 1) % len(tabNames))
		return m, m.fetch(false)
	case "shift+tab", "left", "h":
		m.switchTab((m.tabs.Active + len(tabNames) - 1) % len(tabNames))
		return m, m.fetch(false)
	case "1", "2", "3", "4", "5":
		m.switchTab(int(key[0] - '1'))
		return m, m.fetch(false)
	case "up", "k":
		m.move(-1)
		return m, nil
	case "down", "j":
		m.move(1)
		return m, nil
	case "pgup":
		m.move(-10)
		return m, nil
	case "pgdown":
		m.move(10)
		return m, nil
	case "home", "g":
		if m.tabs.Active == tabPrinters && m.detail != "" {
			m.detailScroll = 0
		} else {
			m.cursor[m.tabs.Active] = 0
		}
		return m, nil
	case "end", "G":
		m.move(1 << 20)
		return m, nil
	case "esc", "backspace":
		if m.detail != "" {
			m.detail, m.detailScroll = "", 0
			m.note = ""
		}
		return m, nil
	}
	return m.tabKey(key)
}

// tabKey is a key that belongs to the active tab.
func (m Model) tabKey(key string) (tea.Model, tea.Cmd) {
	switch m.tabs.Active {
	case tabOverview:
		if key == "s" && m.data.st.Daemon != control.Running {
			return m, m.startDaemon()
		}
	case tabPrinters:
		if m.detail == "" {
			if key == "enter" || key == "space" {
				if rows := m.printers(); len(rows) > 0 {
					m.detail, m.detailScroll = rows[m.cursor[tabPrinters]].serial, 0
					m.note = ""
				}
			}
			return m, nil
		}
		return m.printerKey(key)
	case tabHistory:
		if key == "o" {
			return m, m.openHistory()
		}
	case tabOutbox:
		return m.outboxKey(key)
	case tabSettings:
		if key == "enter" || key == "space" {
			return m.settingsAct()
		}
	}
	return m, nil
}

// click selects what was clicked: a tab, or a row (a second click on the
// selected row opens it, as Enter does).
func (m Model) click(at tea.Mouse) (tea.Model, tea.Cmd) {
	if m.prompt != nil || m.ask != nil || at.Button != tea.MouseLeft {
		return m, nil
	}
	f := m.frame()
	if at.Y >= f.tabsAt && at.Y < f.tabsAt+f.tabLines {
		if i, ok := m.tabs.At(m.width, at.X, at.Y-f.tabsAt); ok {
			m.switchTab(i)
			return m, m.fetch(false)
		}
		return m, nil
	}
	line := at.Y - f.bodyAt
	if line < 0 || line >= len(f.body) || f.hit == nil || m.tabs.Active == tabOverview {
		return m, nil
	}
	row := f.hit(f.start + line)
	if row < 0 {
		return m, nil
	}
	if row == m.cursor[m.tabs.Active] {
		return m.tabKey("enter")
	}
	m.cursor[m.tabs.Active] = row
	return m, nil
}

// frame is the screen laid out: where the tabs and the body are, the body
// lines shown, from which line of the whole body, and which row a body
// line belongs to.
type frame struct {
	header, tabsView string
	tabsAt, tabLines int
	bodyAt, start    int
	body             []string
	foot             []string
	hit              func(line int) int
}

func (m Model) frame() frame {
	w, h := max(m.width, 20), max(m.height, 8)
	var f frame
	f.header = tui.Fit(m.header(w), w)
	f.tabsView = m.tabs.View(m.s, w)
	f.tabsAt = 1
	f.tabLines = strings.Count(f.tabsView, "\n") + 1
	f.bodyAt = f.tabsAt + f.tabLines + 1
	f.foot = m.footer(w, false)
	lines, focus, hit := m.body(w)
	room := max(1, h-f.bodyAt-1-len(f.foot))
	if len(lines) > room {
		if m.scrollable() {
			f.foot = m.footer(w, true)
			room = max(1, h-f.bodyAt-1-len(f.foot))
			f.start = max(0, min(focus, len(lines)-room))
		} else {
			f.start = max(0, min(focus-room+1, len(lines)-room))
		}
		lines = lines[f.start : f.start+room]
	}
	f.body, f.hit = lines, hit
	return f
}

// View draws the screen in the alternate screen, with the mouse on.
func (m Model) View() tea.View {
	v := tea.NewView(m.Render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "Layerdeck"
	return v
}

// Render is the screen as text, for View and for tests.
func (m Model) Render() string {
	f := m.frame()
	w := max(m.width, 20)
	var b strings.Builder
	b.WriteString(f.header + "\n")
	b.WriteString(f.tabsView + "\n\n")
	for _, l := range f.body {
		b.WriteString(tui.Fit(l, w) + "\n")
	}
	pad := max(m.height, 8) - f.bodyAt - len(f.body) - len(f.foot)
	if pad > 0 {
		b.WriteString(strings.Repeat("\n", pad))
	}
	b.WriteString(strings.Join(f.foot, "\n"))
	return b.String()
}

// header is the first line: the version, and whether the daemon runs. In
// a narrow terminal the version gives way.
func (m Model) header(w int) string {
	state := m.s.Dim.Render("reading…")
	switch {
	case !m.loaded:
	case m.data.st.Daemon == control.Running:
		state = m.s.Mark(style.Good) + " " + "daemon running"
	default:
		state = m.s.Mark(style.Bad) + " " + m.s.Bad.Render("Daemon not running")
	}
	text := m.s.Title.Render("Layerdeck") + " " + m.s.Dim.Render(m.d.Version) + "  " + state
	if ansi.StringWidth(text) > w {
		text = m.s.Title.Render("Layerdeck") + "  " + state
	}
	return text
}

// footer is the note (an action's result, a question or a prompt) and the
// key help.
func (m Model) footer(w int, scrolls bool) []string {
	var out []string
	switch {
	case m.prompt != nil:
		out = append(out, tui.Wrap(m.prompt.view(m.s), w)...)
	case m.ask != nil:
		out = append(out, tui.Wrap(m.s.Warn.Render(m.ask.question), w)...)
	case m.note != "":
		out = append(out, tui.Wrap(m.s.Tone(m.noteLv, m.note), w)...)
	}
	return append(out, strings.Split(tui.Help(m.s, w, m.keys(scrolls)...), "\n")...)
}

// keys is the key help for what is on screen.
func (m Model) keys(scrolls bool) []tui.Key {
	switch {
	case m.prompt != nil:
		return []tui.Key{{Keys: "enter", Help: "save"}, {Keys: "esc", Help: "cancel"}}
	case m.ask != nil:
		return []tui.Key{{Keys: "y", Help: "yes"}, {Keys: "n", Help: "no"}}
	}
	var ks []tui.Key
	switch m.tabs.Active {
	case tabOverview:
		if m.loaded && m.data.st.Daemon != control.Running {
			ks = append(ks, tui.Key{Keys: "s", Help: "start the daemon"})
		}
	case tabPrinters:
		if m.detail == "" {
			ks = append(ks, tui.Key{Keys: "enter", Help: "open"})
			break
		}
		ks = append(ks, tui.Key{Keys: "esc", Help: "back"}, tui.Key{Keys: "w", Help: "watcher on/off"},
			tui.Key{Keys: "a", Help: "address"}, tui.Key{Keys: "c", Help: "access code"})
		if p, ok := m.openPrinter(); ok {
			switch trustOf(p) {
			case trustFirst:
				ks = append(ks, tui.Key{Keys: "t", Help: "trust the certificate"})
			case trustChanged:
				ks = append(ks, tui.Key{Keys: "t", Help: "trust the new certificate"})
			}
		}
		ks = append(ks, tui.Key{Keys: "d", Help: "run the checks"})
	case tabHistory:
		ks = append(ks, tui.Key{Keys: "o", Help: "full history"})
	case tabOutbox:
		ks = append(ks, tui.Key{Keys: "f", Help: "send all now"}, tui.Key{Keys: "enter", Help: "retry"},
			tui.Key{Keys: "x", Help: "clear refused"})
	case tabSettings:
		ks = append(ks, tui.Key{Keys: "enter", Help: "change"})
	}
	ks = append(ks, tui.Key{Keys: "tab", Help: "next tab"})
	switch {
	case m.scrollable() && scrolls:
		ks = append(ks, tui.Key{Keys: "↑↓", Help: "scroll"})
	case !m.scrollable() && m.listRows() > 1:
		ks = append(ks, tui.Key{Keys: "↑↓", Help: "move"})
	}
	return append(ks, tui.Key{Keys: "q", Help: "quit"})
}

// body is the active tab's lines, the line to keep in sight, and which
// row each line belongs to (nil for a tab without rows).
func (m Model) body(w int) ([]string, int, func(int) int) {
	if !m.loaded {
		return []string{m.s.Dim.Render("Reading the daemon's status…")}, 0, nil
	}
	switch m.tabs.Active {
	case tabPrinters:
		if m.detail != "" {
			return m.printerDetail(w), m.detailScroll, nil
		}
		return m.printersBody(w)
	case tabHistory:
		return m.historyBody(w)
	case tabOutbox:
		return m.outboxBody(w)
	case tabSettings:
		return m.settingsBody(w)
	}
	return m.overview(w), m.cursor[tabOverview], nil
}

// tableBody is a table under head (lines above it), with its hit test.
func (m Model) tableBody(w int, head []string, t tui.Table) ([]string, int, func(int) int) {
	lines, focus := t.Lines(m.s, w)
	off := len(head)
	return append(head, lines...), focus + off, func(line int) int { return t.RowAt(w, line-off) }
}

// kv is a labelled line: a mark, the label, and text wrapped under
// itself.
func (m Model) kv(lv style.Level, label, text string, w int) []string {
	const indent = 12
	lines := tui.Wrap(text, max(10, w-indent))
	out := []string{m.s.Mark(lv) + " " + style.Pad(label, indent-3) + " " + lines[0]}
	for _, l := range lines[1:] {
		out = append(out, strings.Repeat(" ", indent)+l)
	}
	return out
}

// hanging is text wrapped to w, the first line after first, the rest
// indented as deep.
func hanging(first, text string, w int) []string {
	indent := ansi.StringWidth(first)
	lines := tui.Wrap(text, max(10, w-indent))
	out := []string{first + lines[0]}
	for _, l := range lines[1:] {
		out = append(out, strings.Repeat(" ", indent)+l)
	}
	return out
}
