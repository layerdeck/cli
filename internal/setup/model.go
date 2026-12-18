package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/tui"
)

// ClaimEvery is how often the wizard asks whether a link was approved:
// 12 a minute stays under the server's limit.
const ClaimEvery = 5 * time.Second

// Model is the wizard in a terminal.
type Model struct {
	d      Deps
	s      tui.Styles
	waits  Waits
	width  int
	height int
	tabs   tui.Tabs
	st     State
	loaded bool

	checking   bool
	tokenTried bool
	link       *linking
	// lost counts the link codes in a row the server forgot at their
	// first claim.
	lost    int
	looking bool
	// detail is the printer open on the printers step, -1 for the list.
	detail int
	// scroll is the first line shown of a view that is not a list.
	scroll int
	busy   string
	cursor [StepApply + 1]int

	prompt *prompt
	ask    *confirm
	note   string
	noteLv style.Level

	steps    []ApplyStep
	results  [][]Check
	applying bool
	applied  bool
	cancel   context.CancelFunc
}

// linking is a link in progress: the code, the page to approve it on,
// and the page as a QR code.
type linking struct {
	pending config.PendingLink
	url     string
	qr      []string
	opened  bool
	// answered: a claim was answered "pending", so the server knows the
	// code.
	answered bool
}

// New is the wizard with deps, drawn with colour or without.
func New(d Deps, color bool, w Waits) Model {
	d.defaults()
	return Model{d: d, s: tui.NewStyles(color), waits: w, width: 80, height: 24, tabs: tui.Tabs{Names: StepNames}, detail: -1}
}

// Messages.
type (
	loadedMsg  struct{ st State }
	accountMsg struct{ a AccountState }
	linkMsg    struct {
		p   config.PendingLink
		cfg config.Config
		url string
		err error
	}
	claimTickMsg struct{ code string }
	claimMsg     struct {
		code  string
		token string
		err   error
	}
	prelinkMsg struct {
		token string
		err   error
	}
	lookedMsg struct{ ps PrintersState }
	// inspectedMsg and verifiedMsg name their printer by serial: the list
	// may have been looked at again meanwhile.
	inspectedMsg struct {
		serial string
		in     Inspection
	}
	verifiedMsg struct {
		serial string
		checks []Check
	}
	stepDoneMsg struct {
		i      int
		checks []Check
	}
	noteMsg struct {
		text  string
		level style.Level
	}
	// handedBackMsg: a command that had the terminal ended; the config may
	// have changed.
	handedBackMsg struct{ err error }
)

func note(level style.Level, text string) tea.Cmd {
	return func() tea.Msg { return noteMsg{text: text, level: level} }
}

// Init reads the config, the service and the slicers.
func (m Model) Init() tea.Cmd { return m.load() }

func (m Model) load() tea.Cmd {
	d := m.d
	return func() tea.Msg {
		st := Load(d)
		if d.Service != nil {
			st.Background.Status = d.Service(context.Background())
		}
		if d.Slicers != nil {
			st.Slicers = d.Slicers()
		}
		return loadedMsg{st: st}
	}
}

func (m *Model) checkAccount() tea.Cmd {
	m.checking = true
	d, st := m.d, m.st
	return func() tea.Msg { return accountMsg{a: CheckAccount(context.Background(), d, st)} }
}

// Update handles one message.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
	case loadedMsg:
		keep := m.st
		m.st, m.loaded = msg.st, true
		if keep.Printers.Looked { // a reload after a handed-over command keeps this run's choices
			m.st.Printers, m.st.Skip, m.st.Updates, m.st.Background.Install, m.st.Background.Linger =
				keep.Printers, keep.Skip, keep.Updates, keep.Background.Install, keep.Background.Linger
		}
		return m, m.checkAccount()
	case accountMsg:
		m.checking = false
		m.st.Account = msg.a
		if !m.tokenTried && m.d.LinkToken != "" {
			switchServer := m.d.Server != "" && !api.SameServer(m.d.Server, m.st.Cfg.ServerOrDefault())
			needsLink := switchServer || (!msg.a.Linked() && msg.a.TokenErr == "" && (msg.a.Err == "" || !msg.a.TokenSet))
			if needsLink {
				m.tokenTried = true
				if why := m.st.canTakeToken(m.d.Command); why != "" {
					return m, note(style.Bad, why)
				}
				m.busy = "Linking this computer…"
				d, cfg := m.d, m.st.Cfg
				return m, func() tea.Msg {
					tok, err := claimLinkToken(context.Background(), d, cfg, d.Server)
					return prelinkMsg{token: tok, err: err}
				}
			}
			m.tokenTried = true
		}
	case prelinkMsg:
		m.busy = ""
		switch {
		case msg.err == nil && msg.token != "":
			m.note, m.noteLv = "Linked.", style.Good
			return m, m.load()
		case errors.Is(msg.err, errInvalidLinkToken):
			return m, note(style.Warn, "That setup token is not valid. Press enter to link in your browser.")
		case errors.Is(msg.err, errExpiredLinkToken):
			return m, note(style.Warn, "That setup token expired or was already used. Press enter to link in your browser.")
		default:
			return m, note(style.Warn, "Could not use the setup token ("+reason(msg.err)+"). Press enter to link in your browser.")
		}
	case linkMsg:
		m.busy = ""
		if msg.err == nil {
			msg.err = shownLink(msg.p, msg.url)
		}
		if msg.err != nil {
			m.link = nil
			return m, note(style.Bad, "Could not start a link: "+reason(msg.err)+". Press enter to try again.")
		}
		m.st.Cfg = msg.cfg
		m.link = &linking{pending: msg.p, url: msg.url, qr: QR(msg.url, m.s.Color)}
		m.link.opened = m.d.Open != nil && m.d.Open(msg.url)
		return m, m.claimLater()
	case claimTickMsg:
		if m.link == nil || m.link.pending.Code != msg.code {
			return m, nil
		}
		return m, m.claim()
	case claimMsg:
		return m.claimed(msg)
	case lookedMsg:
		m.looking = false
		m.lookedAgain(msg.ps)
	case inspectedMsg:
		return m.inspected(msg)
	case verifiedMsg:
		m.busy = ""
		if i := m.rowOf(msg.serial); i >= 0 {
			m.st.Printers.Rows[i].Checks = msg.checks
		}
	case stepDoneMsg:
		return m.stepDone(msg)
	case noteMsg:
		m.note, m.noteLv = msg.text, msg.level
	case handedBackMsg:
		if msg.err != nil {
			m.note, m.noteLv = fmt.Sprintf("The command ended with an error (%v). Its messages say what to fix.", msg.err), style.Bad
		} else {
			m.note = ""
		}
		return m, m.load()
	case tea.PasteMsg:
		if m.prompt != nil {
			m.prompt.value += strings.Join(strings.Fields(msg.Content), " ")
		}
	case tea.KeyPressMsg:
		return m.key(msg)
	}
	return m, nil
}

// claimLater asks again in ClaimEvery.
func (m Model) claimLater() tea.Cmd {
	code, sleep := m.link.pending.Code, m.d.Sleep
	return func() tea.Msg {
		if sleep(context.Background(), ClaimEvery) != nil {
			return nil
		}
		return claimTickMsg{code: code}
	}
}

func (m Model) claim() tea.Cmd {
	d, cfg, p := m.d, m.st.Cfg, m.link.pending
	return func() tea.Msg {
		token, err := d.Claim(context.Background(), &cfg, p)
		return claimMsg{code: p.Code, token: token, err: err}
	}
}

func (m Model) claimed(msg claimMsg) (tea.Model, tea.Cmd) {
	if m.link == nil || m.link.pending.Code != msg.code {
		return m, nil
	}
	var he *api.HTTPError
	switch {
	case errors.As(msg.err, &he) && (he.Status == 404 || he.Status == 410):
		if m.link.answered {
			m.lost = 0
		} else if m.lost++; m.lost >= LostCodes {
			m.link, m.lost = nil, 0
			c := lostCodes(m.d.Command, m.st.Cfg.ServerOrDefault())
			return m, note(style.Bad, c.Detail+" "+c.Fix)
		}
		m.link = nil
		return m, m.startLink() // the code expired: a new one
	case errors.As(msg.err, &he) && he.Status == 429:
		return m, m.claimLater()
	case msg.err != nil:
		m.note, m.noteLv = "Asking whether the link was approved failed ("+reason(msg.err)+"). Trying again.", style.Warn
		return m, m.claimLater()
	case msg.token == "":
		m.link.answered = true
		m.note = ""
		return m, m.claimLater()
	}
	m.link, m.lost = nil, 0
	m.note, m.noteLv = "Linked.", style.Good
	return m, m.load()
}

// startLink asks for a code, unless the token could not be kept.
func (m *Model) startLink() tea.Cmd {
	if why := m.st.canTakeToken(m.d.Command); why != "" {
		return note(style.Bad, why)
	}
	m.note = ""
	m.busy = "Asking the server for a code…"
	d, cfg := m.d, m.st.Cfg
	cfg.PendingLink = nil // a new code: an old one may be another server's
	return func() tea.Msg {
		p, url, err := d.StartLink(context.Background(), &cfg)
		return linkMsg{p: p, cfg: cfg, url: url, err: err}
	}
}

// rowOf is the printers step's row for serial, or -1.
func (m Model) rowOf(serial string) int {
	if serial == "" {
		return -1
	}
	return slices.IndexFunc(m.st.Printers.Rows, func(p Printer) bool { return sameSerial(p.Serial, serial) })
}

// lookedAgain takes a new look's rows, keeping this run's work on each
// printer still listed, by serial: a typed access code or address, the
// certificates trusted, the checks and the choice. The cursor stays on
// its printer.
func (m *Model) lookedAgain(ps PrintersState) {
	old := m.st.Printers
	var at string
	if c := m.cursor[StepPrinters]; c < len(old.Rows) {
		at = old.Rows[c].Serial
	}
	for i := range ps.Rows {
		p := &ps.Rows[i]
		j := slices.IndexFunc(old.Rows, func(o Printer) bool { return o.Serial != "" && sameSerial(o.Serial, p.Serial) })
		if j < 0 {
			continue
		}
		o := old.Rows[j]
		p.Code, p.CodeFile, p.NewPin, p.NewFTPSPin = o.Code, o.CodeFile, o.NewPin, o.NewFTPSPin
		if o.Address != "" {
			p.Address, p.Inspection, p.Checks = o.Address, o.Inspection, o.Checks
		}
		if p.OnAccount && p.Supported {
			p.Chosen = o.Chosen && p.Address != ""
		}
	}
	m.st.Printers = ps
	m.cursor[StepPrinters] = max(0, m.rowOf(at))
}

func (m *Model) look() tea.Cmd {
	m.looking = true
	m.detail = -1
	m.note = ""
	d, st := m.d, m.st
	return func() tea.Msg { return lookedMsg{ps: Look(context.Background(), d, st)} }
}

// goTo shows step i; the printers step looks for printers the first
// time.
func (m Model) goTo(i int) (tea.Model, tea.Cmd) {
	if m.applying {
		return m, note(style.Warn, "Wait until the apply list is done, or press s to skip the wait.")
	}
	m.tabs.Active = i
	m.detail, m.scroll = -1, 0
	m.note = ""
	if i == StepPrinters && !m.st.Printers.Looked && !m.looking {
		return m, m.look()
	}
	return m, nil
}

func (m Model) next() (tea.Model, tea.Cmd) {
	if m.tabs.Active < StepApply {
		return m.goTo(m.tabs.Active + 1)
	}
	return m, nil
}

// key handles a key press: a prompt or a question first, then the keys
// every step has, then the step's own.
func (m Model) key(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := k.String()
	if m.prompt != nil {
		return m.promptKey(k)
	}
	if m.ask != nil {
		switch key {
		case "y", "Y":
			ask := m.ask
			m.ask = nil
			m.note = ""
			return ask.yes(m)
		case "n", "N", "esc", "enter":
			ask := m.ask
			m.ask = nil
			m.note = ""
			if ask.no != nil {
				return ask.no(m)
			}
		case "ctrl+c":
			return m, tea.Quit
		}
		return m, nil
	}
	switch key {
	case "ctrl+c":
		if m.cancel != nil {
			m.cancel()
		}
		return m, tea.Quit
	case "q":
		if m.applying {
			return m, note(style.Warn, "Wait until the apply list is done, or press s to skip the wait.")
		}
		return m, tea.Quit
	case "1", "2", "3", "4", "5", "6":
		return m.goTo(int(key[0] - '1'))
	case "up", "k":
		m.move(-1)
		return m, nil
	case "down", "j":
		m.move(1)
		return m, nil
	}
	if !m.loaded {
		return m, nil
	}
	if key == "s" && m.tabs.Active < StepApply && m.detail < 0 && m.link == nil {
		m.st.Skip[m.tabs.Active] = true
		return m.next()
	}
	if (key == "esc" || key == "backspace") && m.detail < 0 && m.link == nil && m.tabs.Active > 0 {
		return m.goTo(m.tabs.Active - 1)
	}
	switch m.tabs.Active {
	case StepAccount:
		return m.accountKey(key)
	case StepPrinters:
		if m.detail >= 0 {
			return m.printerKey(key)
		}
		return m.printersKey(key)
	case StepBackground:
		return m.backgroundKey(key)
	case StepSlicer:
		return m.slicerKey(key)
	case StepUpdates:
		return m.updatesKey(key)
	}
	return m.applyKey(key)
}

// rows is how many rows the step's list has.
func (m Model) rows() int {
	switch m.tabs.Active {
	case StepPrinters:
		if m.detail < 0 {
			return len(m.st.Printers.Rows)
		}
	case StepBackground:
		return len(m.backgroundRows())
	case StepUpdates:
		return 4
	}
	return 0
}

func (m *Model) move(by int) {
	n := m.rows()
	if n == 0 {
		m.scroll = max(0, min(m.scroll+by, m.maxScroll()))
		return
	}
	m.cursor[m.tabs.Active] = max(0, min(m.cursor[m.tabs.Active]+by, n-1))
}

func (m Model) accountKey(key string) (tea.Model, tea.Cmd) {
	a := m.st.Account
	switch key {
	case "esc":
		if m.link != nil {
			m.link = nil
			m.note = "The link was not finished. Enter starts a new one."
			m.noteLv = style.Info
		}
	case "enter":
		switch {
		case m.link != nil, m.checking:
			return m, nil
		case a.Linked() || (a.Err != "" && a.TokenSet):
			m.st.Skip[StepAccount] = false
			return m.next()
		}
		return m, m.startLink()
	case "r":
		if m.link == nil {
			return m, m.startLink()
		}
	case "e":
		m.prompt = &prompt{label: "Server address (https://…)", value: m.st.Cfg.Server, done: func(m *Model, v string) tea.Cmd {
			if v == "" || api.SameServer(v, m.st.Cfg.ServerOrDefault()) {
				return nil
			}
			if _, err := api.ParseServer(v); err != nil {
				return note(style.Bad, fmt.Sprintf("%s cannot be used: %v. Nothing was changed.", api.Shown(v), err))
			}
			return m.run("link", "--server", v)
		}}
	}
	return m, nil
}

// hostShape is an address a printer can have: an IP address or a host
// name, with nothing else in it.
var hostShape = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

func validAddress(v string) bool { return net.ParseIP(v) != nil || hostShape.MatchString(v) }

func (m Model) printersKey(key string) (tea.Model, tea.Cmd) {
	rows := m.st.Printers.Rows
	switch key {
	case "l":
		if !m.looking {
			return m, m.look()
		}
	case "n", "tab":
		if !m.looking {
			m.st.Skip[StepPrinters] = false
			return m.next()
		}
	}
	if m.looking || len(rows) == 0 {
		if key == "enter" && !m.looking {
			m.st.Skip[StepPrinters] = false
			return m.next()
		}
		return m, nil
	}
	i := m.cursor[StepPrinters]
	p := &m.st.Printers.Rows[i]
	switch key {
	case "space", "x":
		if !p.OnAccount || !p.Supported {
			return m, note(style.Info, m.rowHelp(*p))
		}
		m.note = ""
		p.Chosen = !p.Chosen
		if p.Chosen && p.Address == "" {
			return m, m.askAddress(i)
		}
	case "enter":
		if !p.OnAccount || !p.Supported {
			return m, note(style.Info, m.rowHelp(*p))
		}
		p.Chosen = true
		m.detail, m.scroll = i, 0
		m.note = ""
		return m, m.setUp(i)
	case "a":
		if p.OnAccount && p.Supported {
			return m, m.askAddress(i)
		}
	}
	return m, nil
}

// askAddress asks for printer i's address.
func (m *Model) askAddress(i int) tea.Cmd {
	p := m.st.Printers.Rows[i]
	m.prompt = &prompt{label: "Address of " + p.Label() + " (IP address or host name)", value: p.Address,
		done: func(m *Model, v string) tea.Cmd {
			if v == "" {
				return nil
			}
			if !validAddress(v) {
				return note(style.Bad, fmt.Sprintf("%q is not an IP address or a host name. Nothing was changed.", v))
			}
			r := &m.st.Printers.Rows[i]
			r.Address, r.Chosen, r.Inspection, r.Checks = v, true, nil, nil
			if m.detail == i {
				return m.setUp(i)
			}
			return nil
		}}
	return nil
}

// askCode asks for printer i's access code, drawn as dots.
func (m *Model) askCode(i int) tea.Cmd {
	p := m.st.Printers.Rows[i]
	label := "Access code of " + p.Label() + " (on its screen, in the network settings)"
	if p.HasCode() {
		label += ", empty keeps the one set"
	}
	m.prompt = &prompt{label: label, secret: true, done: func(m *Model, v string) tea.Cmd {
		r := &m.st.Printers.Rows[i]
		switch {
		case v == "" && r.HasCode():
		case v == "" || strings.ContainsAny(v, " \t") || len(v) > 64:
			return note(style.Bad, "That is not an access code. It is on the printer's screen, in the network settings.")
		default:
			r.Code, r.CodeFile, r.Checks = v, "", nil
		}
		return m.inspect(i)
	}}
	return nil
}

// setUp walks printer i through what it still needs: an address, an
// access code, then the checks.
func (m *Model) setUp(i int) tea.Cmd {
	p := m.st.Printers.Rows[i]
	switch {
	case p.Address == "":
		return m.askAddress(i)
	case !p.HasCode():
		return m.askCode(i)
	}
	return m.inspect(i)
}

func (m *Model) inspect(i int) tea.Cmd {
	p := m.st.Printers.Rows[i]
	m.note = ""
	m.busy = "Checking " + p.Label() + " at " + p.Address + "…"
	d := m.d
	return func() tea.Msg { return inspectedMsg{serial: p.Serial, in: Inspect(context.Background(), d, p)} }
}

// verify checks printer serial's access code, when it is still listed.
func (m *Model) verify(serial string) tea.Cmd {
	i := m.rowOf(serial)
	if i < 0 {
		m.busy = ""
		return nil
	}
	p := m.st.Printers.Rows[i]
	m.note = ""
	m.busy = "Checking " + p.Label() + "'s access code…"
	d := m.d
	return func() tea.Msg {
		return verifiedMsg{serial: p.Serial, checks: Verify(context.Background(), d, p, d.Command)}
	}
}

func (m Model) inspected(msg inspectedMsg) (tea.Model, tea.Cmd) {
	m.busy = ""
	i := m.rowOf(msg.serial)
	if i < 0 {
		return m, nil // no longer listed
	}
	p := &m.st.Printers.Rows[i]
	in := msg.in
	p.Inspection = &in
	if mqtt, _ := p.Trusts(); mqtt == TrustChanged {
		return m, m.verify(p.Serial) // refused until t: the check says why
	}
	asks := p.Asks(false)
	return m.askTrust(p.Serial, asks, len(asks))
}

// askTrust asks about each certificate in asks in turn, then checks
// printer serial: a yes pins only the certificate its question showed.
func (m Model) askTrust(serial string, asks []CertAsk, total int) (tea.Model, tea.Cmd) {
	i := m.rowOf(serial)
	if len(asks) == 0 || i < 0 {
		return m, m.verify(serial)
	}
	a, rest := asks[0], asks[1:]
	mqttPort, ftpsPort := m.d.Prober.Ports()
	m.ask = &confirm{
		question: trustQuestion(m.st.Printers.Rows[i].Label(), a, mqttPort, ftpsPort, total-len(rest), total),
		yes: func(m Model) (tea.Model, tea.Cmd) {
			if i := m.rowOf(serial); i >= 0 {
				m.st.Printers.Rows[i].Trust(a)
			}
			return m.askTrust(serial, rest, total)
		},
		no: func(m Model) (tea.Model, tea.Cmd) { return m.askTrust(serial, rest, total) },
	}
	return m, nil
}

// trustQuestion asks about one certificate, number n of total: where it
// is presented, its whole fingerprint, and the pin it would replace.
func trustQuestion(label string, a CertAsk, mqttPort, ftpsPort string, n, total int) string {
	where := "on port " + mqttPort + " (MQTT)"
	switch {
	case a.MQTT && a.FTPS:
		where = "on both ports (MQTT " + mqttPort + " and FTPS " + ftpsPort + ")"
	case a.FTPS:
		where = "on port " + ftpsPort + " (FTPS, plate previews)"
	}
	head := ""
	if total > 1 {
		head = fmt.Sprintf("Certificate %d of %d: ", n, total)
	}
	both := ""
	if a.MQTT && a.FTPS {
		both = " One yes trusts it for both."
	}
	if a.Pinned != "" {
		return fmt.Sprintf("%s%s presents a different certificate %s than the one pinned (%s), with sha256 %s.%s Trust it? Do this only if you replaced or reset it, on a network you trust. (y/n)",
			head, label, where, Short(a.Pinned), a.Cert, both)
	}
	return fmt.Sprintf("%s%s presents a certificate with sha256 %s %s.%s Trust it? Only on a network you trust. Nothing secret was sent yet. (y/n)",
		head, label, a.Cert, where, both)
}

func (m Model) printerKey(key string) (tea.Model, tea.Cmd) {
	i := m.detail
	p := &m.st.Printers.Rows[i]
	switch key {
	case "esc", "backspace":
		m.detail, m.scroll = -1, 0
		m.note = ""
	case "enter", "r":
		if m.busy == "" {
			return m, m.setUp(i)
		}
	case "a":
		return m, m.askAddress(i)
	case "c":
		return m, m.askCode(i)
	case "t":
		asks := p.Asks(true)
		if len(asks) == 0 {
			return m, note(style.Info, "No certificate it presents is waiting to be trusted.")
		}
		return m.askTrust(p.Serial, asks, len(asks))
	}
	return m, nil
}

// backgroundRows are the background step's choices.
func (m Model) backgroundRows() []string {
	rows := []string{"install"}
	if m.d.GOOS == "linux" {
		rows = append(rows, "linger")
	}
	return rows
}

func (m Model) backgroundKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "space", "x":
		rows := m.backgroundRows()
		switch rows[min(m.cursor[StepBackground], len(rows)-1)] {
		case "install":
			m.st.Background.Install = !m.st.Background.Install
		case "linger":
			m.st.Background.Linger = !m.st.Background.Linger
		}
	case "enter", "n", "tab":
		m.st.Skip[StepBackground] = false
		return m.next()
	}
	return m, nil
}

func (m Model) slicerKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "c":
		line := m.d.Command()
		return m, tea.Batch(tea.SetClipboard(line), note(style.Good, "Copied the line, where this terminal allows it. Select it with the mouse otherwise."))
	case "enter", "n", "tab":
		m.st.Skip[StepSlicer] = false
		return m.next()
	}
	return m, nil
}

func (m Model) updatesKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "space", "x":
		switch {
		case m.cursor[StepUpdates] == 0:
			m.st.Updates.Auto = !m.st.Updates.Auto
		case m.cursor[StepUpdates] == 2:
			m.st.Updates.Crashes = !m.st.Updates.Crashes
		case m.cursor[StepUpdates] == 3:
			m.st.Updates.Remote = !m.st.Updates.Remote
		case m.st.Updates.Channel == "pre-release":
			m.st.Updates.Channel = "stable"
		default:
			m.st.Updates.Channel = "pre-release"
		}
	case "enter", "n", "tab":
		m.st.Skip[StepUpdates] = false
		return m.next()
	}
	return m, nil
}

func (m Model) applyKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "s":
		if m.applying && m.cancel != nil {
			m.cancel()
		}
	case "enter":
		if m.applying {
			return m, nil
		}
		m.steps = Steps(m.d, m.st, m.waits)
		m.results = make([][]Check, len(m.steps))
		m.applying, m.applied = true, false
		m.note = ""
		return m, m.runStep(0)
	}
	return m, nil
}

func (m *Model) runStep(i int) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	step := m.steps[i]
	return func() tea.Msg {
		defer cancel()
		return stepDoneMsg{i: i, checks: step.Run(ctx)}
	}
}

func (m Model) stepDone(msg stepDoneMsg) (tea.Model, tea.Cmd) {
	if msg.i >= len(m.results) {
		return m, nil
	}
	m.results[msg.i] = msg.checks
	if msg.i+1 < len(m.steps) {
		return m, m.runStep(msg.i + 1)
	}
	m.applying, m.applied, m.cancel = false, true, nil
	return m, nil
}

// run runs a layerdeck command with the terminal handed over.
func (m Model) run(words ...string) tea.Cmd {
	if m.d.Exec != nil {
		return m.d.Exec(words)
	}
	return tea.Exec(&handover{argv: m.d.Argv(words...), shown: m.d.Command(words...)}, func(err error) tea.Msg {
		return handedBackMsg{err: err}
	})
}

// HandedBack is the message a Deps.Exec returns once its command ended.
func HandedBack(err error) tea.Msg { return handedBackMsg{err: err} }

// handover runs a command in the terminal the wizard hands over, then
// waits for Enter, so its messages can be read before the wizard comes
// back.
type handover struct {
	argv          []string
	shown         string
	stdin         io.Reader
	stdout, error io.Writer
}

func (h *handover) SetStdin(r io.Reader)  { h.stdin = r }
func (h *handover) SetStdout(w io.Writer) { h.stdout = w }
func (h *handover) SetStderr(w io.Writer) { h.error = w }

func (h *handover) Run() error {
	if h.stdin == nil {
		h.stdin = os.Stdin
	}
	if h.stdout == nil {
		h.stdout = os.Stdout
	}
	if h.error == nil {
		h.error = os.Stderr
	}
	fmt.Fprintf(h.stdout, "\n$ %s\n\n", h.shown)
	cmd := exec.Command(h.argv[0], h.argv[1:]...) //nolint:gosec // G204: this binary, with words the wizard chose
	cmd.Stdin, cmd.Stdout, cmd.Stderr = h.stdin, h.stdout, h.error
	err := cmd.Run()
	fmt.Fprint(h.stdout, "\nPress Enter to go back to the setup.")
	_, _ = bufio.NewReader(h.stdin).ReadString('\n')
	return err
}

// prompt asks for one line of text: an address, an access code.
type prompt struct {
	label  string
	value  string
	secret bool
	done   func(m *Model, value string) tea.Cmd
}

func (p *prompt) view(s tui.Styles) string {
	shown := p.value
	if p.secret {
		shown = strings.Repeat("•", len([]rune(p.value)))
	}
	return s.Accent.Render(p.label+": ") + shown + "▏"
}

func (m Model) promptKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	p := m.prompt
	switch k.String() {
	case "esc", "ctrl+c":
		m.prompt = nil
		m.note = ""
		return m, nil
	case "enter":
		m.prompt = nil
		m.note = ""
		return m, p.done(&m, strings.TrimSpace(p.value))
	case "backspace":
		if r := []rune(p.value); len(r) > 0 {
			p.value = string(r[:len(r)-1])
		}
	case "ctrl+u":
		p.value = ""
	default:
		if t := k.Key().Text; t != "" && k.Key().Mod&^tea.ModShift == 0 {
			p.value += t
		}
	}
	return m, nil
}

// confirm asks yes or no.
type confirm struct {
	question string
	yes, no  func(m Model) (tea.Model, tea.Cmd)
}

// Run shows the wizard in this terminal until the person quits, and says
// whether an apply list ran with a failure.
func Run(d Deps, color bool, w Waits) (failed bool, err error) {
	final, err := tea.NewProgram(New(d, color, w)).Run()
	if m, ok := final.(Model); ok {
		for _, r := range m.results {
			if Failed(r) {
				failed = true
			}
		}
	}
	return failed, err
}

// statusOf is the service as the step shows it.
func (m Model) statusOf() control.Service { return m.st.Background.Status }
