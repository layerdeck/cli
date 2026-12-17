package screen

import (
	"context"
	"errors"
	"flag"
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

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/style"
	upd "github.com/layerdeck/cli/internal/update"
)

var rewrite = flag.Bool("update", false, "rewrite the screen snapshots in testdata")

const (
	serial     = "01P00A000000001"
	accessCode = "52918374"
)

func ip(n int) *int            { return &n }
func gp(g float64) *float64    { return &g }
func at(s string) time.Time    { t, _ := time.Parse(time.RFC3339, s); return t }
func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// fake is the daemon, the config and the state folder the screen sees.
type fake struct {
	mu       sync.Mutex
	st       control.Status
	cfg      config.Config
	readOnly string
	hist     []history.Entry
	box      []Item
	notSent  map[string]string
	reloads  int
	pokes    int
	flushes  int
	ran      [][]string
	requeued []string
	cleared  int
	opened   []string
	canOpen  bool
	noDaemon bool
	account  *me.Account
	refresh  func() bool
	// looks is what the website says of the channels; nil is a config
	// that cannot be read. looked counts the asks.
	looks  *upd.Looks
	looked int
}

var now = at("2026-12-13T12:00:00Z")

func newFake() *fake {
	f := &fake{
		account: workshop(),
		st: control.Status{
			Daemon: control.Running, Version: "2.0.0-test", StartedAt: stamp(now.Add(-3 * time.Hour)),
			Config: "/home/me/.config/layerdeck/config.v2.json", Server: "https://api.layerdeck.net", Token: control.Set,
			Service:  control.Service{Manager: service.Systemd, Unit: "layerdeck.service", State: service.Installed, Running: true},
			Listener: control.Part{Name: "listener", State: "connected", Since: stamp(now.Add(-3 * time.Hour)), LastTest: stamp(now.Add(-2 * time.Minute))},
			Outbox:   control.OutboxStatus{Waiting: 1, NextTry: stamp(now.Add(30 * time.Second))},
			Printers: []control.Part{{Name: "printer/" + serial, State: "connected", Since: stamp(now.Add(-2 * time.Hour)),
				Job: &control.Job{Name: "benchy", Phase: "running", Percent: ip(42), Layer: ip(12), TotalLayers: ip(80), RemainingMin: ip(34)},
				Slots: []control.Slot{
					{Slot: 0, State: "loaded", Material: "PLA", Name: "Bambu PLA Basic", Colour: "FF8800", Remaining: ip(70)},
					{Slot: 1, State: "empty"},
					{Slot: 16, State: "loaded", Material: "PETG", Name: "Bambu PETG HF", Colour: "1A1A1A", Remaining: ip(35)},
					{Slot: 254, State: "unidentified"},
				}}},
			Problems: []control.Problem{},
		},
		cfg: config.Config{Version: 2, Token: "tok-SECRET-0001", Printers: []config.Printer{
			{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: strings.Repeat("ab", 32)},
		}},
		hist: []history.Entry{
			{At: stamp(now.Add(-time.Hour)), From: history.FromPrinter, Title: "benchy", Printer: "Bench", Result: "completed"},
			{At: stamp(now.Add(-26 * time.Hour)), From: history.FromSlicer, Title: "cable clips plate 1", Printer: "Bambu Lab P1S",
				Grams: gp(18.42), Outbox: "0001-print-aa.json"},
		},
		box: []Item{{Name: "0001-print-aa.json", Kind: "print", What: "cable clips plate 1", Created: stamp(now.Add(-26 * time.Hour)),
			Tries: 3, LastError: "the server answered 503"}},
	}
	at := stamp(now.Add(-time.Minute))
	f.looks = &upd.Looks{Site: upd.DefaultSite, Channels: []control.ChannelRelease{
		{Channel: upd.Stable, None: true, CheckedAt: at, TriedAt: at},
		{Channel: upd.PreRelease, Latest: "2.0.0-test", CheckedAt: at, TriedAt: at},
	}}
	return f
}

func (f *fake) deps() Deps {
	return Deps{
		Status: func(context.Context) control.Status {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.st
		},
		Config: func() (config.Config, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.cfg, nil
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
			}
			return err
		},
		Reload: func(context.Context) error {
			f.reloads++
			if f.noDaemon {
				return fmt.Errorf("dial: %w", control.ErrNoDaemon)
			}
			return nil
		},
		Poke: func(context.Context) error {
			f.pokes++
			return nil
		},
		Flush: func(context.Context) string {
			f.flushes++
			return "Sent 1; nothing waits."
		},
		History: func() ([]history.Entry, error) { return f.hist, nil },
		Outbox:  func() []Item { return f.box },
		NotSent: func() map[string]string { return f.notSent },
		Requeue: func(name string) error {
			f.requeued = append(f.requeued, name)
			return nil
		},
		ClearRejected: func() (int, error) {
			f.cleared++
			return 1, nil
		},
		Command: func(words ...string) string { return strings.Join(append([]string{"layerdeck"}, words...), " ") },
		Argv:    func(words ...string) []string { return append([]string{"layerdeck"}, words...) },
		Exec: func(words []string) tea.Cmd {
			f.ran = append(f.ran, words)
			return note(0, "ran "+strings.Join(words, " "))
		},
		Open: func(u string) bool {
			f.opened = append(f.opened, u)
			return f.canOpen
		},
		Account: func() (me.Account, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.account == nil {
				return me.Account{}, false
			}
			return *f.account, true
		},
		RefreshAccount: func(context.Context) bool {
			if f.refresh == nil {
				return false
			}
			return f.refresh()
		},
		LookReleases: func(context.Context) (upd.Looks, bool) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.looked++
			if f.looks == nil {
				return upd.Looks{}, false
			}
			return *f.looks, true
		},
		Now:     func() time.Time { return now },
		GOOS:    "linux",
		Version: "2.0.0-test",
	}
}

func workshop() *me.Account {
	a := me.Account{Email: "maker@example.com"}
	a.Workspace.ID, a.Workspace.Name = "w1", "Workshop"
	return &a
}

// screen is a model driven in a test: every command it returns is run
// at once, except the refresh timer's.
type screen struct {
	t *testing.T
	m Model
}

func open(t *testing.T, f *fake, width, height int) *screen {
	t.Helper()
	s := &screen{t: t, m: New(f.deps(), false)}
	s.feed(tea.WindowSizeMsg{Width: width, Height: height})
	s.do(s.m.Init())
	return s
}

func (s *screen) feed(msg tea.Msg) {
	s.t.Helper()
	next, cmd := s.m.Update(msg)
	s.m = next.(Model)
	if d, ok := msg.(dataMsg); ok && d.chained {
		return // the refresh timer: not run in tests
	}
	s.do(cmd)
}

func (s *screen) do(cmd tea.Cmd) {
	s.t.Helper()
	if cmd == nil {
		return
	}
	msg := cmd()
	switch msg := msg.(type) {
	case nil, tea.QuitMsg:
		return
	case tea.BatchMsg:
		for _, c := range msg {
			s.do(c)
		}
		return
	}
	s.feed(msg)
}

// press types keys: names such as "enter", or text, a key per rune.
func (s *screen) press(keys ...string) *screen {
	s.t.Helper()
	for _, k := range keys {
		if code, ok := named[k]; ok {
			s.feed(tea.KeyPressMsg{Code: code})
			continue
		}
		for _, r := range k {
			s.feed(keyMsg(string(r)))
		}
	}
	return s
}

var named = map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab, "down": tea.KeyDown,
	"up": tea.KeyUp, "backspace": tea.KeyBackspace}

func keyMsg(k string) tea.KeyPressMsg {
	r := []rune(k)[0]
	if r == ' ' {
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	}
	return tea.KeyPressMsg{Code: r, Text: k}
}

func (s *screen) view() string { return s.m.Render() }

// text is the screen as one line of words: a sentence the screen wrapped
// still reads as one.
func (s *screen) text() string { return strings.Join(strings.Fields(ansi.Strip(s.view())), " ") }

// golden compares the screen with testdata/name.txt; -update writes it.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".txt")
	if *rewrite {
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
		t.Fatalf("%v (run go test ./internal/screen -update to write it)", err)
	}
	if got != string(want) {
		t.Errorf("%s differs; got:\n%s\nwant:\n%s", path, got, want)
	}
}

// Every tab, at a desktop terminal's width and at a phone's, matches its
// snapshot, and no line is wider than the terminal.
func TestEachTabMatchesItsSnapshot(t *testing.T) {
	for _, width := range []int{100, 40} {
		f := newFake()
		s := open(t, f, width, 30)
		shots := map[string]string{"overview": s.view()}
		s.press("2")
		shots["printers"] = s.view()
		s.press("enter")
		shots["printer"] = s.view()
		s.press("esc", "3")
		shots["history"] = s.view()
		s.press("4")
		shots["outbox"] = s.view()
		s.press("5")
		shots["settings"] = s.view()
		for name, got := range shots {
			golden(t, fmt.Sprintf("%s-%d", name, width), got)
			for i, l := range strings.Split(got, "\n") {
				if w := ansi.StringWidth(l); w > width {
					t.Errorf("%s at %d: line %d is %d wide: %q", name, width, i, w, l)
				}
			}
			if lines := strings.Count(got, "\n") + 1; lines != 30 {
				t.Errorf("%s at %d: %d lines, want the terminal's 30", name, width, lines)
			}
		}
	}
}

// A narrow terminal drops the version from the first line, never
// whether the daemon runs.
func TestANarrowHeaderKeepsTheDaemonsState(t *testing.T) {
	f := newFake()
	d := f.deps()
	d.Version = "2.0.0-alpha.4+long.build"
	s := &screen{t: t, m: New(d, false)}
	s.feed(tea.WindowSizeMsg{Width: 40, Height: 20})
	s.do(s.m.Init())
	if first := strings.Split(s.view(), "\n")[0]; first != "Layerdeck  ● daemon running" {
		t.Errorf("first line %q", first)
	}
}

func TestTheOverviewShowsTheLiveJobAndTheOutbox(t *testing.T) {
	got := open(t, newFake(), 100, 30).view()
	for _, want := range []string{"daemon running", "Bench  connected, printing benchy: 42 %, layer 12 of 80, 34m left",
		"1 waiting, next try in 30s", "connected, last Test 2m ago", "✓ No problems", "auto-update off, pre-release channel"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "Not yet tested") {
		t.Errorf("Linux is tested, yet:\n%s", got)
	}
}

func TestTestedPlatformsAndWindowsUntestedNotice(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		f := newFake()
		d := f.deps()
		d.GOOS = goos
		s := &screen{t: t, m: New(d, false)}
		s.feed(tea.WindowSizeMsg{Width: 120, Height: 30})
		s.do(s.m.Init())
		if got := s.view(); strings.Contains(got, "Not yet tested") {
			t.Errorf("%s is tested, yet:\n%s", goos, got)
		}
	}
	f := newFake()
	d := f.deps()
	d.GOOS = "windows"
	s := &screen{t: t, m: New(d, false)}
	s.feed(tea.WindowSizeMsg{Width: 120, Height: 30})
	s.do(s.m.Init())
	if got := s.view(); !strings.Contains(got, "Not yet tested on a real Windows PC. It may not work. Please report what happens.") {
		t.Errorf("windows:\n%s", got)
	}
	want, err := release.ReadTested(filepath.Join("..", "..", "release", "tested"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(Tested, want) {
		t.Errorf("screen.Tested = %q, release/tested = %q", Tested, want)
	}
}

// With no daemon the screen still opens, says so, and offers to start it
// the way this computer can.
func TestWithNoDaemonItSaysSoAndOffersToStartIt(t *testing.T) {
	for _, c := range []struct {
		svc  control.Service
		ran  string
		note string
	}{
		{control.Service{Manager: service.Systemd, State: service.Missing}, "service install", ""},
		{control.Service{Manager: service.Systemd, Unit: "layerdeck.service", State: service.Installed}, "service restart", ""},
		{control.Service{Manager: service.None, State: service.Missing}, "", "Start the daemon in another terminal with: layerdeck run"},
	} {
		f := newFake()
		f.st.Daemon, f.st.Printers, f.st.Service = control.NotRunning, []control.Part{}, c.svc
		f.st.Problems = []control.Problem{{ID: "daemon_not_running", Summary: "the Layerdeck daemon is not running", Fix: "layerdeck service install"}}
		s := open(t, f, 80, 30)
		got := s.view()
		for _, want := range []string{"Daemon not running", "s start the daemon", "Bench  not followed: the daemon is not running", "✗ 1 problem"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in\n%s", want, got)
			}
		}
		s.press("s")
		ran := ""
		if len(f.ran) > 0 {
			ran = strings.Join(f.ran[0], " ")
		}
		if ran != c.ran || !strings.Contains(s.text(), c.note) {
			t.Errorf("%+v: ran %q, screen\n%s", c.svc, ran, s.view())
		}
	}
}

// A printer's watcher turned off is saved as "enabled": false and the
// daemon reads it at once; turned on again, the key goes.
func TestThePrinterWatcherTurnsOffAndOnAtOnce(t *testing.T) {
	f := newFake()
	s := open(t, f, 80, 30)
	s.press("2", "enter", "w")
	if p := f.cfg.Printers[0]; p.Enabled == nil || *p.Enabled || f.reloads != 1 {
		t.Fatalf("after w: enabled %v, reloads %d", p.Enabled, f.reloads)
	}
	if got := s.view(); !strings.Contains(got, "Saved. The daemon uses it now.") || !strings.Contains(got, "watcher off") {
		t.Errorf("after w:\n%s", got)
	}
	s.press("w")
	if p := f.cfg.Printers[0]; p.Enabled != nil || f.reloads != 2 {
		t.Errorf("after w again: enabled %v, reloads %d", p.Enabled, f.reloads)
	}
}

func TestTheAddressIsEditedAndChecked(t *testing.T) {
	f := newFake()
	s := open(t, f, 80, 30)
	s.press("2", "enter", "a")
	for range len("192.168.1.50") {
		s.press("backspace")
	}
	s.press("not an address!", "enter")
	if f.cfg.Printers[0].IP != "192.168.1.50" || !strings.Contains(s.view(), "is not an IP address or a host name") {
		t.Errorf("a bad address: ip %q\n%s", f.cfg.Printers[0].IP, s.view())
	}
	s.press("a", "backspace", "backspace", "6", "0", "enter")
	if f.cfg.Printers[0].IP != "192.168.1.60" || f.reloads != 1 {
		t.Errorf("ip %q, reloads %d", f.cfg.Printers[0].IP, f.reloads)
	}
}

// An access code typed in shows as dots, is saved, and never shows
// anywhere on the screen.
func TestAnAccessCodeIsNeverShown(t *testing.T) {
	f := newFake()
	s := open(t, f, 80, 30)
	s.press("2", "enter", "c")
	const typed = "87654321"
	for _, r := range typed {
		s.press(string(r))
		if strings.Contains(s.view(), string(r)+"▏") {
			t.Fatalf("the prompt shows what was typed:\n%s", s.view())
		}
	}
	if !strings.Contains(s.view(), "••••••••▏") {
		t.Errorf("no dots:\n%s", s.view())
	}
	s.press("enter")
	if f.cfg.Printers[0].AccessCode != typed {
		t.Fatalf("saved %q", f.cfg.Printers[0].AccessCode)
	}
	f.readOnly = "it is a link to /nix/store/x (managed elsewhere, such as Nix); change that file instead"
	s.press("c")
	for _, r := range "11112222" {
		s.press(string(r))
	}
	s.press("enter")
	if !strings.Contains(s.view(), `set "access_code" to the code on its screen`) {
		t.Errorf("read-only advice:\n%s", s.view())
	}
	for i := range 6 {
		s.press(fmt.Sprint(i%5 + 1))
		got := s.view()
		for _, secret := range []string{typed, accessCode, "11112222", "tok-SECRET-0001"} {
			if strings.Contains(got, secret) {
				t.Errorf("tab %d shows %s:\n%s", i%5+1, secret, got)
			}
		}
	}
}

// A read-only config changes nothing and gets the line to put in it.
func TestAReadOnlyConfigShowsTheLineToChange(t *testing.T) {
	f := newFake()
	f.readOnly = "it has no write permission for its owner (read-only, or managed by an administrator?)"
	s := open(t, f, 100, 30)
	s.press("5", "down", "down", "down", "down", "enter")
	got := strings.Join(strings.Fields(s.view()), " ")
	if f.cfg.AutoUpdate != nil || f.reloads != 0 || !strings.Contains(got, `To turn auto-update on, put this line in it: "auto_update": true`) {
		t.Errorf("auto-update %v, reloads %d\n%s", f.cfg.AutoUpdate, f.reloads, s.view())
	}
	if !strings.Contains(got, "(read-only)") {
		t.Errorf("the config row does not say read-only:\n%s", s.view())
	}
	// The channel's line names its real key.
	s.press("down", "enter")
	if got := strings.Join(strings.Fields(s.view()), " "); !strings.Contains(got, `put this line in it: "update_channel": "stable"`) {
		t.Errorf("the channel's line:\n%s", s.view())
	}
}

func TestSettingsApplyAtOnce(t *testing.T) {
	f := newFake()
	f.noDaemon = true
	s := open(t, f, 100, 30)
	s.press("5", "down", "down", "down", "down", "enter")
	if f.cfg.AutoUpdate == nil || !*f.cfg.AutoUpdate || !strings.Contains(s.view(), "The daemon is not running, and uses this when it starts.") {
		t.Errorf("auto-update %v\n%s", f.cfg.AutoUpdate, s.view())
	}
	// A pre-release follows the pre-release channel until told otherwise.
	s.press("down", "enter")
	if f.cfg.UpdateChannel != "stable" {
		t.Errorf("channel %q", f.cfg.UpdateChannel)
	}
	s.press("down", "enter")
	if f.cfg.AMSPreview == nil || *f.cfg.AMSPreview {
		t.Errorf("previews %v", f.cfg.AMSPreview)
	}
	s.press("enter")
	if f.cfg.AMSPreview != nil {
		t.Errorf("previews on again: %v", f.cfg.AMSPreview)
	}
	// Crash reports: on until turned off, and their row says what one
	// holds. Off is written as false, so it stays off; on again is true.
	s.press("down")
	if got := strings.Join(strings.Fields(s.view()), " "); !strings.Contains(got, "Crash reports on") ||
		!strings.Contains(got, "Enter turns crash reports off. A crash report holds this version") {
		t.Errorf("the crash reports row:\n%s", s.view())
	}
	s.press("enter")
	if f.cfg.CrashReports == nil || *f.cfg.CrashReports || !strings.Contains(s.view(), "Crash reports  off") {
		t.Errorf("crash reports %v\n%s", f.cfg.CrashReports, s.view())
	}
	s.press("enter")
	if f.cfg.CrashReports == nil || !*f.cfg.CrashReports {
		t.Errorf("crash reports not on again: %v", f.cfg.CrashReports)
	}
	s.press("g", "down", "enter") // link again
	s.press("down", "enter", "n") // unlink, then no
	s.press("enter", "y")         // unlink, then yes
	s.press("g", "enter", "https://api.example.org", "enter")
	want := [][]string{{"link"}, {"unlink"}, {"link", "--server", "https://api.example.org"}}
	if !slices.EqualFunc(f.ran, want, slices.Equal) {
		t.Errorf("ran %q, want %q", f.ran, want)
	}
}

func TestOutboxActions(t *testing.T) {
	f := newFake()
	f.box = append(f.box, Item{Name: "0002-event-bb.json", Kind: "event", What: "benchy completed", Created: stamp(now.Add(-time.Hour)),
		Tries: 1, LastError: "refused (422)", Refused: true})
	s := open(t, f, 100, 30)
	s.press("4", "f")
	if f.pokes != 1 || !strings.Contains(s.view(), "The daemon is sending the outbox now.") {
		t.Errorf("pokes %d\n%s", f.pokes, s.view())
	}
	s.press("down", "enter", "y")
	if !slices.Equal(f.requeued, []string{"0002-event-bb.json"}) || f.pokes != 2 {
		t.Errorf("requeued %q, pokes %d", f.requeued, f.pokes)
	}
	s.press("x", "y")
	if f.cleared != 1 || !strings.Contains(s.view(), "Deleted 1 refused items.") {
		t.Errorf("cleared %d\n%s", f.cleared, s.view())
	}
	f.st.Daemon = control.NotRunning
	s.press("1", "4", "f")
	if f.flushes != 1 || !strings.Contains(s.view(), "Sent 1; nothing waits.") {
		t.Errorf("flushes %d\n%s", f.flushes, s.view())
	}
}

// The full history opens in the browser; where none can open (over SSH)
// its address is shown.
func TestTheFullHistoryOpensOrShowsItsAddress(t *testing.T) {
	f := newFake()
	s := open(t, f, 100, 30)
	s.press("3", "o")
	if !strings.Contains(s.view(), "Open this address in a browser: https://www.layerdeck.net/prints") {
		t.Errorf("over SSH:\n%s", s.view())
	}
	f.canOpen = true
	s.press("o")
	if !strings.Contains(s.view(), "Opened https://www.layerdeck.net/prints in the browser.") {
		t.Errorf("with a browser:\n%s", s.view())
	}
}

// The history says whether a print from the slicer still waits.
func TestTheHistorySaysWhatStillWaits(t *testing.T) {
	f := newFake()
	s := open(t, f, 100, 30)
	s.press("3")
	if got := s.view(); !strings.Contains(got, "waiting") || !strings.Contains(got, "18.4 g") || !strings.Contains(got, "completed") {
		t.Errorf("history:\n%s", got)
	}
	f.box = nil
	s.press("o") // any action looks again
	if got := s.view(); strings.Contains(got, "waiting") || !strings.Contains(got, "sent") {
		t.Errorf("after the send:\n%s", got)
	}
}

func TestTheMouseSelectsTabsAndRows(t *testing.T) {
	f := newFake()
	s := open(t, f, 100, 30)
	x := strings.Index(ansi.Strip(strings.Split(s.view(), "\n")[1]), "History")
	s.feed(tea.MouseClickMsg{X: x, Y: 1, Button: tea.MouseLeft})
	if s.m.tabs.Active != tabHistory {
		t.Fatalf("a click on History opened tab %d", s.m.tabs.Active)
	}
	lines := strings.Split(s.view(), "\n")
	row := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "cable clips") })
	s.feed(tea.MouseClickMsg{X: 5, Y: row, Button: tea.MouseLeft})
	if s.m.cursor[tabHistory] != 1 {
		t.Errorf("a click on the second row selected %d", s.m.cursor[tabHistory])
	}
	s.feed(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	if s.m.cursor[tabHistory] != 0 {
		t.Errorf("the wheel up left the cursor on %d", s.m.cursor[tabHistory])
	}
}

func TestAChangedCertificateIsTrustedAgainWithTheTerminal(t *testing.T) {
	f := newFake()
	f.st.Printers[0].State, f.st.Printers[0].Detail = "certificate_changed", "the printer presented another certificate"
	s := open(t, f, 100, 30)
	s.press("2", "enter")
	if !strings.Contains(s.view(), "t trust the new certificate") {
		t.Errorf("no re-trust key:\n%s", s.view())
	}
	s.press("t", "d")
	want := [][]string{{"ams", "--serial", serial, "--repin"}, {"doctor"}}
	if !slices.EqualFunc(f.ran, want, slices.Equal) {
		t.Errorf("ran %q", f.ran)
	}
}

func TestAnUntrustedCertificateIsTrustedWithTheTerminal(t *testing.T) {
	f := newFake()
	f.cfg.Printers[0].CertSHA256 = ""
	f.st.Printers[0].State, f.st.Printers[0].Detail = "not_trusted", "the certificate of printer "+serial+" is not trusted yet"
	s := open(t, f, 100, 30)
	s.press("2", "enter")
	if !strings.Contains(s.view(), "t trust the certificate") {
		t.Errorf("no trust key:\n%s", s.view())
	}
	s.press("t")
	want := [][]string{{"ams", "--serial", serial}}
	if !slices.EqualFunc(f.ran, want, slices.Equal) {
		t.Errorf("ran %q", f.ran)
	}

	// Even when the daemon is not running yet, an unpinned configured printer offers t.
	f = newFake()
	f.cfg.Printers[0].CertSHA256 = ""
	f.st.Daemon, f.st.Printers = control.NotRunning, nil
	s = open(t, f, 100, 30)
	s.press("2", "enter")
	if !strings.Contains(s.view(), "t trust the certificate") {
		t.Errorf("no trust key when daemon stopped:\n%s", s.view())
	}
	s.press("t")
	if !slices.EqualFunc(f.ran, want, slices.Equal) {
		t.Errorf("ran %q", f.ran)
	}

	// Without an address yet, pressing t explains what to set first.
	f = newFake()
	f.cfg.Printers[0].CertSHA256, f.cfg.Printers[0].IP = "", ""
	f.st.Daemon, f.st.Printers = control.NotRunning, nil
	s = open(t, f, 100, 30)
	s.press("2", "enter", "t")
	if len(f.ran) != 0 || !strings.Contains(s.text(), "Set the printer's address and access code first") {
		t.Errorf("ran %q:\n%s", f.ran, s.view())
	}
}

func TestQuitEndsTheScreen(t *testing.T) {
	_, cmd := open(t, newFake(), 80, 24).m.Update(keyMsg("q"))
	if cmd == nil || !errors.Is(errQuit(cmd), errQuitting) {
		t.Error("q does not quit")
	}
}

var errQuitting = errors.New("quit")

func errQuit(cmd tea.Cmd) error {
	if _, ok := cmd().(tea.QuitMsg); ok {
		return errQuitting
	}
	return nil
}

func TestUntestedIsEmptyForATestedPlatform(t *testing.T) {
	if Untested("linux", []string{"linux"}) != "" || Untested("freebsd", []string{"linux"}) == "" {
		t.Error("Untested")
	}
}

// A short terminal scrolls the overview until its last line shows, and
// no further.
func TestTheOverviewScrollsToItsEnd(t *testing.T) {
	f := newFake()
	s := open(t, f, 40, 12)
	if strings.Contains(s.view(), "No problems") {
		t.Fatalf("the overview fits in 12 lines:\n%s", s.view())
	}
	for range 40 {
		s.press("down")
	}
	if !strings.Contains(s.view(), "No problems") {
		t.Errorf("scrolled to the end:\n%s", s.view())
	}
	s.press("up")
	if strings.Contains(s.view(), "No problems") {
		t.Errorf("one line up still shows the end: the cursor ran past it\n%s", s.view())
	}
}

// Text from a printer or the slicer is shown without the escape sequences
// it carries, and a colour that is not hex is not shown.
func TestPrinterTextIsShownSafely(t *testing.T) {
	f := newFake()
	evil := "x\x1b[2J\x1b]52;c;eA==\x07y"
	f.st.Printers[0].Job.Name = evil
	f.st.Printers[0].Slots[0].Name = evil
	f.st.Printers[0].Slots[0].Material = evil
	f.st.Printers[0].Slots[0].Colour = "\x1b[31m"
	f.hist[0].Title, f.hist[0].Printer = evil, evil
	s := open(t, f, 100, 30)
	shots := []string{s.view()}
	s.press("2", "enter")
	shots = append(shots, s.view())
	s.press("esc", "3")
	shots = append(shots, s.view())
	for _, got := range shots {
		if strings.Contains(got, "\x1b[2J") || strings.Contains(got, "\x1b]52") || strings.Contains(got, "\x07") || strings.Contains(got, "#\x1b") {
			t.Errorf("an escape sequence got through:\n%q", got)
		}
		if !strings.Contains(got, "x[2J]52;c;eA==y") {
			t.Errorf("the text is not shown:\n%s", got)
		}
	}
}

// A print the server refused shows as refused after its refused copy is
// deleted, and one cleared while it waited as not sent; never as sent.
func TestARefusedPrintIsNeverShownAsSent(t *testing.T) {
	f := newFake()
	f.box = nil
	f.hist = append(f.hist, history.Entry{At: stamp(now.Add(-30 * time.Hour)), From: history.FromSlicer, Title: "cleared one",
		Printer: "Bambu Lab P1S", Grams: gp(5), Outbox: "0002-print-bb.json"})
	f.notSent = map[string]string{"0001-print-aa.json": "refused", "0002-print-bb.json": "cleared"}
	s := open(t, f, 100, 30)
	s.press("3")
	got := s.text()
	if strings.Contains(got, "yesterday sent") || !strings.Contains(got, "cable clips plate 1 Bambu Lab P1S yesterday refused") ||
		!strings.Contains(got, "cleared one Bambu Lab P1S yesterday not sent") {
		t.Errorf("history:\n%s", got)
	}
}

// The Overview names the account and workspace the token belongs to, as
// the server last said; with no answer yet it says nothing about them.
func TestTheOverviewNamesTheAccount(t *testing.T) {
	f := newFake()
	if got := open(t, f, 100, 30).text(); !strings.Contains(got, "Account maker@example.com, workspace Workshop") {
		t.Errorf("no account in\n%s", got)
	}
	f.account = nil
	if got := open(t, f, 100, 30).text(); strings.Contains(got, "Account") {
		t.Errorf("an unknown account shows:\n%s", got)
	}
}

// The account is read again beside the look, never in it: a server that
// does not answer keeps the screen as it is, and once it answers the
// screen looks again and shows it.
func TestTheAccountIsReadAgainBesideTheLook(t *testing.T) {
	f := newFake()
	f.account = nil
	release := make(chan struct{})
	asked := 0
	f.refresh = func() bool {
		asked++
		<-release
		f.mu.Lock()
		f.account = workshop()
		f.mu.Unlock()
		return true
	}
	m := New(f.deps(), false)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	batch, ok := m.Init()().(tea.BatchMsg)
	if !ok || len(batch) != 3 {
		t.Fatalf("Init is not the look, the refresh and the look at the channels side by side: %#v", batch)
	}
	// The look answers while the refresh still waits on the server.
	next, _ = m.Update(batch[0]())
	m = next.(Model)
	if !strings.Contains(m.Render(), "daemon running") || asked != 0 {
		t.Fatalf("the look waited for the account (asked %d):\n%s", asked, m.Render())
	}
	close(release)
	msg := batch[1]()
	next, cmd := m.Update(msg)
	m = next.(Model)
	next, _ = m.Update(cmd())
	m = next.(Model)
	if !strings.Contains(m.Render(), "maker@example.com") || asked != 1 {
		t.Errorf("after the refresh (asked %d):\n%s", asked, m.Render())
	}
}

// Slots carry the website's names, not the printer's numbers.
func TestSlotNamesAreTheWebsites(t *testing.T) {
	for slot, want := range map[int]string{0: "AMS 1 slot 1", 1: "AMS 1 slot 2", 3: "AMS 1 slot 4", 5: "AMS 2 slot 2",
		15: "AMS 4 slot 4", 16: "AMS HT 1", 19: "AMS HT 4", 254: "External spool", 255: "External spool 2"} {
		if got := SlotName(slot); got != want {
			t.Errorf("slot %d: %q, want %q", slot, got, want)
		}
	}
	s := open(t, newFake(), 100, 30).press("2", "enter")
	for _, want := range []string{"AMS 1 slot 1", "AMS 1 slot 2", "AMS HT 1", "External spool"} {
		if !strings.Contains(s.view(), want) {
			t.Errorf("missing %q in\n%s", want, s.view())
		}
	}
}

// The Updates lines: a newer release of the followed channel says when it
// installs, the other channel says how to switch to it, and a website
// that does not answer keeps the last answer.
func TestTheOverviewShowsEachChannelsNewestRelease(t *testing.T) {
	at := stamp(now.Add(-time.Minute))
	for _, c := range []struct {
		name  string
		cfg   func(*config.Config)
		looks []control.ChannelRelease
		want  []string
	}{
		{"available", func(c *config.Config) { on := true; c.AutoUpdate = &on }, []control.ChannelRelease{
			{Channel: upd.PreRelease, Latest: "2.0.0-zeta.1", CheckedAt: at, TriedAt: at}, {Channel: upd.Stable, None: true, CheckedAt: at, TriedAt: at}},
			[]string{"● Updates auto-update on, pre-release channel pre-release 2.0.0-zeta.1 available, installs within 10m stable none published yet"}},
		{"latest", nil, []control.ChannelRelease{{Channel: upd.PreRelease, Latest: "2.0.0-test", CheckedAt: at, TriedAt: at}},
			[]string{"pre-release 2.0.0-test, latest stable none published yet"}},
		{"other channel newer", func(c *config.Config) { c.UpdateChannel = upd.Stable }, []control.ChannelRelease{
			{Channel: upd.PreRelease, Latest: "2.0.0-zeta.1", CheckedAt: at, TriedAt: at}, {Channel: upd.Stable, None: true, CheckedAt: at, TriedAt: at}},
			[]string{"auto-update off, stable channel stable none published yet pre-release 2.0.0-zeta.1 available, switch with layerdeck config set update_channel pre-release"}},
		{"unreachable", nil, []control.ChannelRelease{{Channel: upd.PreRelease, Latest: "2.0.0-test", CheckedAt: stamp(now.Add(-3 * time.Hour)),
			TriedAt: stamp(now), Error: "could not read", Unreachable: true}},
			[]string{"pre-release couldn't reach www.layerdeck.net, checked 3h ago: 2.0.0-test, latest"}},
		{"unreachable, never read", nil, []control.ChannelRelease{{Channel: upd.PreRelease, TriedAt: stamp(now), Error: "could not read", Unreachable: true}},
			[]string{"pre-release couldn't reach www.layerdeck.net stable none published yet"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFake()
			if c.cfg != nil {
				c.cfg(&f.cfg)
			}
			f.looks.Channels = c.looks
			got := open(t, f, 160, 30).text()
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in\n%s", want, got)
				}
			}
		})
	}
}

// The screen asks the website when it opens, then only once its last
// look is update.LookFor old, and never two at once; before the first
// answer the channels read "checking…".
func TestTheScreenAsksTheWebsiteAtMostEveryFewMinutes(t *testing.T) {
	f := newFake()
	clock := now
	d := f.deps()
	d.Now = func() time.Time { return clock }
	m := New(d, false)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	batch := m.Init()().(tea.BatchMsg)
	next, _ = m.Update(batch[0]()) // the status, before the website answers
	m = next.(Model)
	if got := strings.Join(strings.Fields(m.Render()), " "); !strings.Contains(got, "pre-release checking…") {
		t.Errorf("before the first answer:\n%s", m.Render())
	}
	// Refreshes while the first look is under way ask nothing more.
	for range 5 {
		clock = clock.Add(upd.LookFor)
		if _, cmd := m.Update(dataMsg{data: m.data}); cmd != nil {
			t.Fatal("asked again while a look was under way")
		}
	}
	// The website answers now.
	base := clock
	for i := range f.looks.Channels {
		f.looks.Channels[i].TriedAt = stamp(base)
	}
	next, _ = m.Update(batch[2]())
	m = next.(Model)
	if f.looked != 1 {
		t.Fatalf("%d asks at open", f.looked)
	}
	// The status refreshes every 2 s: no ask until the look is LookFor old.
	for clock = base.Add(Refresh); clock.Sub(base) < upd.LookFor; clock = clock.Add(Refresh) {
		next, cmd := m.Update(dataMsg{data: m.data})
		m = next.(Model)
		if cmd != nil {
			t.Fatalf("asked again %s after the last look", clock.Sub(base))
		}
	}
	next, cmd := m.Update(dataMsg{data: m.data})
	m = next.(Model)
	if cmd == nil {
		t.Fatalf("did not ask once the look was %s old", clock.Sub(base))
	}
	if _, ok := cmd().(releasesMsg); !ok || f.looked != 2 {
		t.Errorf("%d asks", f.looked)
	}
	if _, cmd := m.Update(dataMsg{data: m.data}); cmd != nil {
		t.Error("asked again while a look was under way")
	}
}

// Submitting a prompt clears a stale note from an earlier failed input
// even when the new submission leaves the value unchanged.
func TestPromptSubmitClearsStaleNote(t *testing.T) {
	f := newFake()
	s := open(t, f, 100, 30)
	s.press("5", "enter", "ctrl+u", "http://not-secure.example.org", "enter")
	if !strings.Contains(s.text(), "cannot be used") {
		t.Fatalf("missing validation note:\n%s", s.view())
	}
	s.press("enter", "enter")
	if strings.Contains(s.text(), "cannot be used") || s.m.note != "" {
		t.Errorf("stale note remained after submitting unchanged server:\n%s", s.view())
	}
}

// Printer detail dots reflect each setting's state: green when configured
// and working, yellow when unset/untrusted, red when refused/changed,
// hollow when watcher is off.
func TestPrinterDetailDotsReflectSettingStates(t *testing.T) {
	f := newFake()
	m := New(f.deps(), true)
	next, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = next.(Model)
	m.data = data{st: f.st, cfg: f.cfg, account: f.account}
	m.loaded, m.tabs.Active, m.detail = true, tabPrinters, serial
	got := m.Render()
	good := m.s.Mark(style.Good)
	for _, want := range []string{good + " Watcher", good + " Address", good + " Code", good + " Cert"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	// CAFile counts as a trusted certificate with a green dot.
	f.cfg.Printers[0].CertSHA256 = ""
	f.cfg.Printers[0].CAFile = "/etc/layerdeck/ca.pem"
	m.data.cfg = f.cfg
	got = m.Render()
	if !strings.Contains(got, good+" Cert") || !strings.Contains(got, "CA file (/etc/layerdeck/ca.pem)") {
		t.Errorf("CA file cert row:\n%s", got)
	}

	// Refused access code and changed cert turn red; watcher off turns hollow.
	f.cfg.Printers[0].CAFile = ""
	f.cfg.Printers[0].CertSHA256 = strings.Repeat("ab", 32)
	f.st.Printers[0].State = "access_refused"
	m.data.cfg, m.data.st = f.cfg, f.st
	if !strings.Contains(m.Render(), m.s.Mark(style.Bad)+" Code") {
		t.Errorf("refused code not red:\n%s", m.Render())
	}
	f.st.Printers[0].State = "certificate_changed"
	m.data.st = f.st
	if !strings.Contains(m.Render(), m.s.Mark(style.Bad)+" Cert") {
		t.Errorf("changed cert not red:\n%s", m.Render())
	}
	off := false
	f.cfg.Printers[0].Enabled = &off
	m.data.cfg = f.cfg
	if !strings.Contains(m.Render(), m.s.Mark(style.Info)+" Watcher") {
		t.Errorf("disabled watcher not hollow:\n%s", m.Render())
	}
}

// ↑↓ move only appears on lists with more than one row, and ↑↓ scroll
// only appears when a non-list view overflows (and actually scrolls it).
func TestMoveAndScrollKeysMatchWhatCanActuallyMove(t *testing.T) {
	// Single-printer list hides ↑↓ move.
	f := newFake()
	s := open(t, f, 100, 30)
	s.press("2")
	if strings.Contains(s.view(), "↑↓") {
		t.Errorf("single printer list showed ↑↓:\n%s", s.view())
	}

	// Printer detail that fits hides ↑↓; a short terminal scrolls and shows ↑↓ scroll.
	s.press("enter")
	if strings.Contains(s.view(), "↑↓") {
		t.Errorf("fitting printer detail showed ↑↓:\n%s", s.view())
	}
	s.feed(tea.WindowSizeMsg{Width: 80, Height: 12})
	if !strings.Contains(s.view(), "↑↓ scroll") || strings.Contains(s.view(), "External spool") {
		t.Fatalf("short printer detail did not advertise scroll or already fit:\n%s", s.view())
	}
	for range 20 {
		s.press("down")
	}
	if !strings.Contains(s.view(), "External spool") {
		t.Errorf("could not scroll printer detail to the last slot:\n%s", s.view())
	}
	s.press("home")
	if s.m.detailScroll != 0 {
		t.Errorf("home left detailScroll at %d", s.m.detailScroll)
	}

	// Two-printer list shows ↑↓ move and moves between them.
	f = newFake()
	f.cfg.Printers = append(f.cfg.Printers, config.Printer{Serial: "01P00A000000002", Name: "Office", IP: "192.168.1.51"})
	s = open(t, f, 100, 30)
	s.press("2")
	if !strings.Contains(s.view(), "↑↓ move") {
		t.Errorf("two-printer list missing ↑↓ move:\n%s", s.view())
	}
	s.press("down")
	if s.m.cursor[tabPrinters] != 1 {
		t.Errorf("down moved to %d, want 1", s.m.cursor[tabPrinters])
	}

	// Short overview shows ↑↓ scroll.
	s = open(t, newFake(), 80, 12)
	if !strings.Contains(s.view(), "↑↓ scroll") {
		t.Errorf("short overview missing ↑↓ scroll:\n%s", s.view())
	}
}
