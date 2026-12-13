package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/watcher"
)

const (
	serial     = "01P00A000000001"
	serial2    = "01P00A000000002"
	stranger   = "01S00C000000009"
	token      = "tok-SECRET-0001"
	accessCode = "52918374"
	newToken   = "tok-SECRET-0002"
)

var (
	certA = strings.Repeat("ab", 32)
	certB = strings.Repeat("cd", 32)
	t0    = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
)

// prober is a fake printer at each address: which ports answer, the
// certificate each presents, and the access code it takes.
type prober struct {
	mu      sync.Mutex
	down    map[string]bool // "address:port"
	cert    map[string]string
	code    string
	checked []string
	// ca is the CA check's answer per "address:port"; verified the checks
	// asked, as "port caFile".
	ca       map[string]error
	verified []string
	// reached is every "address:port" Reach was asked for.
	reached []string
}

func (p *prober) Ports() (string, string) { return "8883", "990" }

func (p *prober) Reach(_ context.Context, address, port string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reached = append(p.reached, address+":"+port)
	if p.down[address+":"+port] {
		return errors.New("connection refused")
	}
	return nil
}

func (p *prober) Presented(_ context.Context, address, _, port string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.cert[address+":"+port]; ok {
		return c, nil
	}
	return certA, nil
}

func (p *prober) VerifyCA(_ context.Context, address, _, port, caFile string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.verified = append(p.verified, port+" "+caFile)
	return p.ca[address+":"+port]
}

func (p *prober) Checks(_ context.Context, dp driver.Printer) []driver.Check {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.checked = append(p.checked, dp.Serial+" "+dp.CertSHA256)
	out := []driver.Check{{ID: "printer", Level: driver.LevelOK, Detail: dp.Address + ":8883"}}
	if dp.AccessCode != p.code {
		return append(out, driver.Check{ID: "access", Level: driver.LevelFail, Detail: "refused: not authorized"})
	}
	return append(out, driver.Check{ID: "access", Level: driver.LevelOK, Detail: "access code accepted"})
}

// fake is the server, the network, the daemon, the service manager and
// the config init sees.
type fake struct {
	mu       sync.Mutex
	cfg      config.Config
	readOnly string
	saves    int

	account  *me.Account
	rejected bool
	meStatus int // an HTTP status /v1/bridge/me answers for the old token
	claims   int // claims answered "pending" before the token
	started  int
	remote   []Remote
	found    []driver.Found
	prober   *prober
	steps    []string // pause, resume, install, reload, exec

	svc        control.Service
	noManager  bool
	installErr error
	daemon     *control.Status
	tests      int                      // daemon status calls before LastTest changes
	onStatus   func(st *control.Status) // changes the daemon's status at each call
	slicers    []Slicer
	now        time.Time
	ran        [][]string
	linkServer string
}

func newFake() *fake {
	a := me.Account{Email: "maker@example.com"}
	a.Workspace.ID, a.Workspace.Name = "w1", "Workshop"
	return &fake{
		cfg:     config.Config{Version: 2, Token: token, Site: "https://www.layerdeck.net"},
		account: &a,
		remote: []Remote{
			{ID: "p1", Name: "Bench", Serial: serial, Model: "P1S", Family: "bambu"},
			{ID: "p2", Name: "Office", Serial: serial2, Model: "A1", Family: "bambu", LocalIP: "192.168.1.51"},
			{ID: "p3", Name: "Prusa", Serial: "CZPX1234", Model: "MK4", Family: "prusa"},
		},
		found: []driver.Found{
			{Serial: serial, Model: "P1S", Address: "192.168.1.50", Connection: "lan", Bound: "no", Firmware: "01.08.00.00"},
			{Serial: stranger, Model: "X1C", Address: "192.168.1.70", Connection: "cloud", Name: "Garage"},
		},
		prober:  &prober{down: map[string]bool{}, cert: map[string]string{}, ca: map[string]error{}, code: accessCode},
		svc:     control.Service{Manager: service.Systemd, Unit: "layerdeck.service", State: service.Missing},
		slicers: []Slicer{{Name: "Bambu Studio", Dir: "/home/me/.config/BambuStudio", Menu: slicerKinds[0].menu}},
		now:     t0,
	}
}

// newFakeWith is newFake changed by set.
func newFakeWith(set func(f *fake)) *fake {
	f := newFake()
	set(f)
	return f
}

func (f *fake) record(step string) {
	f.mu.Lock()
	f.steps = append(f.steps, step)
	f.mu.Unlock()
}

func (f *fake) Steps() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.steps)
}

func (f *fake) deps() Deps {
	d := Deps{
		GOOS: "linux", Tested: []string{"linux"}, Version: "2.0.0-test",
		Config: func() (config.Config, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			c := f.cfg
			c.Printers = slices.Clone(f.cfg.Printers)
			return c, nil
		},
		ReadOnly: func() string { return f.readOnly },
		Update: func(change func(c *config.Config) (bool, error)) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.readOnly != "" {
				return &config.ReadOnlyError{Path: "/home/me/.config/layerdeck/config.v2.json", Reason: f.readOnly}
			}
			c := f.cfg
			c.Printers = slices.Clone(f.cfg.Printers)
			changed, err := change(&c)
			if err == nil && changed {
				f.cfg = c
				f.saves++
			}
			return err
		},
		Account: func(_ context.Context, _, tok string) (me.Account, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.rejected && tok == token {
				return me.Account{}, &api.HTTPError{Status: 401}
			}
			if f.meStatus != 0 && tok == token {
				return me.Account{}, &api.HTTPError{Status: f.meStatus}
			}
			return *f.account, nil
		},
		StartLink: func(_ context.Context, cfg *config.Config) (config.PendingLink, string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.started++
			p := config.PendingLink{Code: fmt.Sprintf("ABCD-%04d", f.started), ClaimSecret: "claim-SECRET", Server: cfg.ServerOrDefault()}
			cfg.PendingLink = &p
			return p, "https://www.layerdeck.net/link?code=" + p.Code, nil
		},
		Claim: func(_ context.Context, cfg *config.Config, _ config.PendingLink) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.claims > 0 {
				f.claims--
				return "", nil
			}
			f.cfg.Token, f.rejected = newToken, false
			cfg.Token, cfg.PendingLink = newToken, nil
			return newToken, nil
		},
		LinkServer: func(_ context.Context, server string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.linkServer = server
			f.cfg.Server = server
			return nil
		},
		Printers: func(context.Context, string, string) ([]Remote, error) { return f.remote, nil },
		Discover: func(_ context.Context, wait time.Duration) ([]driver.Found, error) {
			if wait != DiscoverFor {
				return nil, fmt.Errorf("listened %s", wait)
			}
			return f.found, nil
		},
		Prober: f.prober,
		Pause: func(_ context.Context, s string) (func(), error) {
			f.record("pause " + s)
			return func() { f.record("resume " + s) }, nil
		},
		Service: func(context.Context) control.Service { return f.svc },
		Install: func(_ context.Context, linger bool) (string, error) {
			f.record(fmt.Sprintf("install linger=%v", linger))
			if f.installErr != nil {
				return "", f.installErr
			}
			f.mu.Lock()
			f.daemon = f.running()
			f.mu.Unlock()
			return "wrote /home/me/.config/systemd/user/layerdeck.service\nstarted layerdeck.service\n", nil
		},
		Daemon: func(context.Context) (control.Status, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.daemon == nil {
				return control.Status{}, fmt.Errorf("dial: %w", control.ErrNoDaemon)
			}
			if f.onStatus != nil {
				f.onStatus(f.daemon)
			}
			st := *f.daemon
			if f.tests > 0 {
				f.tests--
				if f.tests == 0 {
					f.daemon.Listener.LastTest = t0.Add(time.Minute).Format(time.RFC3339)
				}
			}
			return st, nil
		},
		Reload: func(context.Context) error {
			f.record("reload")
			return nil
		},
		Slicers: func() []Slicer { return f.slicers },
		Command: func(words ...string) string {
			return strings.Join(append([]string{"/home/me/bin/layerdeck"}, words...), " ")
		},
		Argv: func(words ...string) []string { return append([]string{"/home/me/bin/layerdeck"}, words...) },
		Exec: func(words []string) tea.Cmd {
			f.mu.Lock()
			f.ran = append(f.ran, words)
			f.mu.Unlock()
			return func() tea.Msg { return HandedBack(nil) }
		},
		Open: func(string) bool { return false },
		Now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.now
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			f.mu.Lock()
			f.now = f.now.Add(d)
			f.mu.Unlock()
			return ctx.Err()
		},
	}
	if f.noManager {
		d.Install = nil
	}
	return d
}

// running is a daemon that follows every printer of the config.
func (f *fake) running() *control.Status {
	st := &control.Status{Daemon: control.Running, Listener: control.Part{Name: "listener", State: "connected"}}
	for _, p := range f.cfg.Printers {
		st.Printers = append(st.Printers, control.Part{Name: "printer/" + p.Serial, State: watcher.StateConnected})
	}
	return st
}

// waits are short: the fake clock moves with each Sleep.
var waits = Waits{Daemon: 2 * time.Second, Printers: 2 * time.Second, Test: 10 * time.Second, Every: time.Second}

// wizard is a Model driven in a test: every command it returns runs at
// once.
type wizard struct {
	t *testing.T
	m Model
}

func open(t *testing.T, f *fake, width, height int) *wizard {
	t.Helper()
	w := &wizard{t: t, m: New(f.deps(), false, waits)}
	w.feed(tea.WindowSizeMsg{Width: width, Height: height})
	w.do(w.m.Init())
	return w
}

func (w *wizard) feed(msg tea.Msg) {
	w.t.Helper()
	next, cmd := w.m.Update(msg)
	w.m = next.(Model)
	w.do(cmd)
}

func (w *wizard) do(cmd tea.Cmd) {
	w.t.Helper()
	if cmd == nil {
		return
	}
	msg := cmd()
	switch msg := msg.(type) {
	case nil, tea.QuitMsg:
		return
	case tea.BatchMsg:
		for _, c := range msg {
			w.do(c)
		}
		return
	}
	if fmt.Sprintf("%T", msg) == "tea.setClipboardMsg" {
		return
	}
	w.feed(msg)
}

var named = map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "down": tea.KeyDown,
	"up": tea.KeyUp, "backspace": tea.KeyBackspace, "space": tea.KeySpace}

// press types keys: names such as "enter", or text, a key per rune.
func (w *wizard) press(keys ...string) *wizard {
	w.t.Helper()
	for _, k := range keys {
		if code, ok := named[k]; ok {
			msg := tea.KeyPressMsg{Code: code}
			if k == "space" {
				msg.Text = " "
			}
			w.feed(msg)
			continue
		}
		for _, r := range k {
			w.feed(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
	return w
}

func (w *wizard) view() string { return w.m.Render() }

// text is the screen as one line of words.
func (w *wizard) text() string { return strings.Join(strings.Fields(ansi.Strip(w.view())), " ") }

func (w *wizard) has(wants ...string) {
	w.t.Helper()
	got := w.text()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			w.t.Errorf("missing %q in\n%s", want, w.view())
		}
	}
}

// golden compares a view with testdata/name.txt; -update writes it.
func golden(t *testing.T, name, got string, width int) {
	t.Helper()
	for i, l := range strings.Split(got, "\n") {
		if lw := ansi.StringWidth(l); lw > width {
			t.Errorf("%s: line %d is %d wide: %q", name, i, lw, l)
		}
	}
	path := filepath.Join("testdata", name+".txt")
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test ./internal/setup -update to write it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs; got:\n%s\nwant:\n%s", path, got, want)
	}
}
