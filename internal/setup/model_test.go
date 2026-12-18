package setup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/watcher"
)

var update = flag.Bool("update", false, "rewrite the wizard snapshots in testdata")

// Each step, at a desktop terminal's width and at a phone's, matches its
// snapshot, and no line is wider than the terminal.
func TestEachStepMatchesItsSnapshot(t *testing.T) {
	for _, width := range []int{100, 40} {
		f := newFake()
		f.rejected = true
		w := open(t, f, width, 44)
		shots := map[string]string{"account-rejected": w.view()}
		d := w.m.d
		d.Sleep = func(context.Context, time.Duration) error { return errors.New("the test looks now") }
		w.m.d = d
		w.press("enter")
		shots["account-linking"] = w.view()
		w = open(t, newFake(), width, 44)
		shots["account"] = w.view()
		w.press("enter")
		shots["printers"] = w.view()
		w.press("enter", accessCode, "enter")
		shots["printer-trust"] = w.view()
		w.press("y")
		shots["printer-checked"] = w.view()
		w.press("esc", "n")
		shots["background"] = w.view()
		w.press("enter")
		shots["slicer"] = w.view()
		w.press("enter")
		shots["updates"] = w.view()
		w.press("enter")
		shots["summary"] = w.view()
		w.press("enter")
		shots["applied"] = w.view()
		for name, got := range shots {
			golden(t, fmt.Sprintf("%s-%d", name, width), got, width)
			if lines := strings.Count(got, "\n") + 1; lines != 44 {
				t.Errorf("%s at %d: %d lines, want the terminal's 44", name, width, lines)
			}
		}
	}
}

// Step 1: a linked computer shows its account and goes on; the untested
// notice shows on macOS and Windows only.
func TestTheAccountStepShowsTheLinkedAccount(t *testing.T) {
	w := open(t, newFake(), 100, 40)
	w.has("Account maker@example.com, workspace Workshop", "Server api.layerdeck.net", "This computer is linked.")
	if strings.Contains(w.text(), "Not yet tested") {
		t.Errorf("Linux is tested:\n%s", w.view())
	}
	w.press("enter")
	if w.m.tabs.Active != StepPrinters {
		t.Errorf("enter stayed on step %d", w.m.tabs.Active)
	}
	for goos, want := range map[string]string{"darwin": "Not yet tested on a real Mac.", "windows": "Not yet tested on a real Windows PC."} {
		f := newFake()
		d := f.deps()
		d.GOOS = goos
		w := &wizard{t: t, m: New(d, false, waits)}
		w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
		w.do(w.m.Init())
		w.has(want + " It may not work. Please report what happens.")
	}
}

// A rejected token is linked again: a code, the page, a QR code, then
// approval, which shows the account.
func TestARejectedTokenIsLinkedAgainWithACodeAndAQRCode(t *testing.T) {
	f := newFake()
	f.rejected = true
	f.claims = 2 // pending twice, then approved
	w := open(t, f, 100, 60)
	w.has("The server rejected this computer's token (revoked?).", "Enter links it again")
	w.press("enter")
	w.has("Linked.", "Account maker@example.com, workspace Workshop")
	if f.started != 1 {
		t.Errorf("%d links started", f.started)
	}
	if f.cfg.Token != newToken {
		t.Errorf("the token was not saved")
	}
}

func TestTheLinkScreenShowsTheCodeThePageAndAQRCode(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	w := open(t, f, 100, 60)
	w.has("Account not linked yet", "Enter links this computer")
	// Stop the fake's claims from approving: show the waiting screen.
	d := w.m.d
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) { return "", nil }
	d.Sleep = func(context.Context, time.Duration) error { return errors.New("the test looks now") }
	w.m.d = d
	w.feed(tea.KeyPressMsg{Code: tea.KeyEnter})
	w.has("Approve this computer", "Open https://www.layerdeck.net/link?code=ABCD-0001", "Code ABCD-0001", "Or scan:")
	if !strings.Contains(w.view(), "█") {
		t.Errorf("no QR code:\n%s", w.view())
	}
	w.press("esc")
	w.has("The link was not finished")
}

// A read-only config without token_file cannot take a token: init says
// so before asking the server for a code.
func TestAReadOnlyConfigCannotTakeAToken(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	f.readOnly = "it is a link to /nix/store/abc-config (managed elsewhere, such as Nix); change that file instead"
	w := open(t, f, 100, 40)
	w.press("enter")
	w.has("cannot take a token", `"token_file": "FILE"`)
	if f.started != 0 {
		t.Errorf("a link was started")
	}
}

// Another server: init hands the terminal to link --server.
func TestAnotherServerRunsLinkWithTheTerminal(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 40)
	w.press("e", "https://layerdeck.example.org", "enter")
	if len(f.ran) != 1 || strings.Join(f.ran[0], " ") != "link --server https://layerdeck.example.org" {
		t.Errorf("ran %q", f.ran)
	}
	w.press("e", "http://not-secure.example.org", "enter")
	w.has("cannot be used")
}

// Step 2: the account's printers and the ones heard, matched by serial,
// each with what it needs.
func TestThePrintersStepMatchesTheAccountAndTheNetwork(t *testing.T) {
	w := open(t, newFake(), 120, 40)
	w.press("2")
	w.has("[x] Bench P1S 192.168.1.50 heard", "[x] Office A1 192.168.1.51 not heard",
		"[ ] Prusa MK4 not supported yet (prusa)", "[ ] Garage X1C 192.168.1.70 heard, not on your account")
	w.press("down", "down", "down")
	w.has("is on this network but not on your account. Add it at https://www.layerdeck.net/workshop/printers")
	w.press("space")
	if w.m.st.Printers.Rows[3].Chosen {
		t.Error("a printer not on the account was chosen")
	}
}

// Setting up a printer: the access code typed as dots, the ports and the
// certificate checked with the daemon's watcher paused, the certificate
// trusted on yes, then the code tried.
func TestSettingUpAPrinterAsksTheCodeAndTrustsTheCertificate(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 40)
	w.press("2", "enter")
	if w.m.prompt == nil || !w.m.prompt.secret {
		t.Fatalf("no hidden prompt for the code:\n%s", w.view())
	}
	w.press(accessCode)
	if strings.Contains(w.view(), accessCode) || !strings.Contains(w.view(), "••••••••") {
		t.Errorf("the code shows:\n%s", w.view())
	}
	w.press("enter")
	w.has("presents a certificate with sha256 "+certA, "Trust it?")
	w.press("y")
	w.has("Port 8883 answers (MQTT)", "Port 990 answers (FTPS)", "Certificate trusted (sha256 abababababababab…)",
		"Access code accepted", "LAN-only on", "Dev mode unknown on this firmware")
	if got := strings.Join(f.Steps(), ","); got != "pause "+serial+",resume "+serial+",pause "+serial+",resume "+serial {
		t.Errorf("pauses %s", got)
	}
	if p := w.m.st.Printers.Rows[0]; p.NewPin != certA || p.NewFTPSPin != "" {
		t.Errorf("pins %q %q", p.NewPin, p.NewFTPSPin)
	}
}

// A certificate not trusted: the code is never sent.
func TestACertificateNotTrustedKeepsTheCode(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 40)
	w.press("2", "enter", accessCode, "enter", "n")
	w.has("Nothing is pinned for it yet. The access code was not sent.", "Access code not checked: the certificate is not trusted yet")
	if len(f.prober.checked) != 0 {
		t.Errorf("the code was tried: %q", f.prober.checked)
	}
	w.press("t", "y")
	w.has("Access code accepted")
}

// A failing check names what is blocked and what to change.
func TestAFailingCheckSaysItsFix(t *testing.T) {
	f := newFake()
	f.prober.down["192.168.1.50:8883"] = true
	f.prober.down["192.168.1.50:990"] = true
	w := open(t, f, 100, 50)
	w.press("2", "enter", accessCode, "enter")
	w.has("Bench at 192.168.1.50 does not answer on port 8883 (MQTT): connection refused. Layerdeck cannot follow it.",
		"fix Check that the printer is on and on this network, and that 192.168.1.50 is its address",
		"does not answer on port 990 (FTPS)", "Access code not checked: port 8883 does not answer")
}

// A changed certificate is refused until the person says the printer was
// replaced or reset.
func TestAChangedCertificateNeedsAYes(t *testing.T) {
	f := newFake()
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: certB}}
	w := open(t, f, 100, 50)
	w.press("2", "enter")
	w.has("presents a different certificate than the one pinned", "Trust the new one only if you replaced or reset this printer")
	w.press("t")
	w.has("only if you replaced or reset it")
	w.press("y")
	w.has("Certificate trusted", "Access code accepted")
}

// A wrong access code is refused with the fix.
func TestAWrongAccessCodeIsRefused(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 50)
	w.press("2", "enter", "11111111", "enter", "y")
	w.has("The printer did not take the access code", "Type the code again exactly as the printer's screen shows it")
	w.press("c", accessCode, "enter")
	w.has("Access code accepted")
}

// A printer not heard gets its address typed.
func TestAPrinterNotHeardTakesATypedAddress(t *testing.T) {
	f := newFake()
	f.remote[1].LocalIP = ""
	w := open(t, f, 100, 40)
	w.press("2", "down")
	w.has("not heard, enter its address", "Press a to type its address")
	w.press("a", "not an address!", "enter")
	w.has("is not an IP address or a host name")
	w.press("a", "192.168.1.60", "enter")
	if p := w.m.st.Printers.Rows[1]; p.Address != "192.168.1.60" || !p.Chosen {
		t.Errorf("row %+v", p)
	}
	if strings.Contains(w.text(), "is not an IP address") || w.m.note != "" {
		t.Errorf("stale address error remained:\n%s", w.view())
	}
}

// Step 3: the service choice, lingering on Linux, and a unit managed
// elsewhere left as it is.
func TestTheBackgroundStep(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 40)
	w.press("3")
	w.has("[x] Run the daemon in the background, from login", "[x] Keep it running while you are logged out")
	w.press("down", "space")
	if w.m.st.Background.Linger {
		t.Error("linger stayed on")
	}
	f.svc = serviceManaged()
	w = open(t, f, 100, 40)
	w.press("3")
	w.has("It is managed outside Layerdeck", "init leaves it as it is, shows the lines to put in it")
	f.noManager = true
	f.svc.Manager = service.None
	w = open(t, f, 100, 40)
	w.press("3")
	w.has("No service manager here: start the daemon yourself with: /home/me/bin/layerdeck run")
}

// Step 4: the line for the OS, where it goes, and nothing written.
func TestTheSlicerStepShowsTheLineAndTheMenu(t *testing.T) {
	f := newFake()
	f.slicers[0].Hooked = 1
	w := open(t, f, 100, 40)
	w.press("4")
	w.has("/home/me/bin/layerdeck", "Bambu Studio in 1 preset already", "Others, Post-processing Scripts", "never changes a slicer's files")
	w.press("c")
	w.has("Copied the line")
	f.slicers = nil
	w = open(t, f, 100, 40)
	w.press("4")
	w.has("No Bambu Studio, OrcaSlicer or PrusaSlicer settings found", "PrusaSlicer Print Settings, Output options")
}

// Step 5: auto-update preselected on; the channel switches.
func TestTheUpdatesStep(t *testing.T) {
	w := open(t, newFake(), 100, 40)
	w.press("5")
	w.has("Auto-update on", "Channel stable")
	w.press("space", "down", "space")
	w.has("Auto-update off", "Channel pre-release")
	// A config that says off starts off.
	f := newFake()
	off := false
	f.cfg.AutoUpdate = &off
	w = open(t, f, 100, 40)
	w.press("5")
	w.has("Auto-update off")
}

// Step 5 says crash reports are on, with yes preselected, says what one
// holds, and writes crash_reports only when the person turns them off.
func TestTheUpdatesStepHasCrashReportsOnWithYesPreselected(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 40)
	w.press("5")
	w.has("Crash reports yes, send them")
	w.press("down", "down")
	w.has("Crash reports are on. Space turns them off.", "the Go error text for a runtime error",
		"Never a token, an access code, a path, a serial or what a file holds.")
	w.press("6")
	w.has("crash reports on")
	w.press("enter")
	w.has("Done. q quits")
	if f.cfg.CrashReports != nil || !f.cfg.CrashReportsOn() {
		t.Errorf("a yes wrote crash_reports %v", *f.cfg.CrashReports)
	}
	f = newFake()
	w = open(t, f, 100, 40)
	w.press("5", "down", "down", "space")
	w.has("Crash reports no, send none", "Crash reports are off. Space turns them on.")
	w.press("6")
	w.has("crash reports off")
	w.press("enter")
	w.has("Done. q quits")
	if f.cfg.CrashReports == nil || *f.cfg.CrashReports {
		t.Errorf("a no wrote crash_reports %v, want false", f.cfg.CrashReports)
	}
	// A config that says false starts off, and a run that keeps it writes nothing new.
	w = open(t, f, 100, 40)
	w.press("5")
	w.has("Crash reports no, send none")
}

// Step 6: every choice applied, with a result each.
func TestApplyRunsEveryStepWithAResult(t *testing.T) {
	f := newFake()
	f.tests = 3
	w := open(t, f, 100, 60)
	w.press("2", "enter", accessCode, "enter", "y", "esc", "6")
	w.has("Account maker@example.com", "Printers Bench, Office (not checked)", "Background install the service, running while logged out",
		"Updates auto-update on, stable channel, crash reports on")
	w.press("enter")
	w.has("Config saved", "Service installed and started", "Daemon running", "Bench connected", "Office connected", "Test answered", "Done. q quits")
	if len(f.cfg.Printers) != 2 {
		t.Fatalf("printers %+v", f.cfg.Printers)
	}
	bench := f.cfg.Printers[0]
	if bench.Serial != serial || bench.IP != "192.168.1.50" || bench.AccessCode != accessCode || bench.CertSHA256 != certA || bench.PrinterID != "p1" {
		t.Errorf("bench %+v", bench)
	}
	if f.cfg.AutoUpdate == nil || !*f.cfg.AutoUpdate {
		t.Error("auto-update was not saved on")
	}
	if !strings.Contains(strings.Join(f.Steps(), ","), "install linger=true") {
		t.Errorf("steps %q", f.Steps())
	}
}

// A failed step says its fix and the others still run.
func TestAFailedApplyStepLeavesTheOthersInPlace(t *testing.T) {
	f := newFake()
	f.installErr = errors.New("could not write the unit file /home/me/.config/systemd/user/layerdeck.service (permission denied); make that folder writable, then run: layerdeck service install")
	w := open(t, f, 100, 60)
	w.press("6", "enter")
	w.has("Config saved", "Service Could not install it: could not write the unit file", "Daemon not running, so nothing follows the printers yet.",
		"fix Start it with: /home/me/bin/layerdeck service install", "Printers none chosen",
		"Done, with a step that failed")
	if f.saves != 1 {
		t.Errorf("the config was saved %d times", f.saves)
	}
}

// A read-only config gets the lines to put in it, never the access code.
func TestAReadOnlyConfigGetsTheLines(t *testing.T) {
	f := newFake()
	f.readOnly = "it is a link to /nix/store/abc-config (managed elsewhere, such as Nix); change that file instead"
	w := open(t, f, 160, 60)
	w.press("2", "enter", accessCode, "enter", "y", "esc", "6")
	w.has("the config is read-only")
	w.press("enter")
	w.has("Nothing was written", "Put these lines in it", `"auto_update": true`, `"serial": "`+serial+`", "ip": "192.168.1.50"`,
		`"cert_sha256": "`+certA+`"`, `"access_code": "<the code on its screen>"`)
	if strings.Contains(w.view(), accessCode) {
		t.Errorf("the code shows:\n%s", w.view())
	}
}

// A running daemon is told to read the new settings, and a skipped
// service is not installed.
func TestARunningDaemonReadsTheNewSettings(t *testing.T) {
	f := newFake()
	f.daemon = f.running()
	w := open(t, f, 100, 60)
	w.press("3", "s", "6", "enter")
	w.has("Service skipped", "Daemon running, and read the new settings")
	if s := strings.Join(f.Steps(), ","); strings.Contains(s, "install") || !strings.Contains(s, "reload") {
		t.Errorf("steps %s", s)
	}
}

// Skipped steps change nothing on apply.
func TestSkippedStepsChangeNothing(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 60)
	w.press("2", "s", "s", "s", "s")
	if w.m.tabs.Active != StepApply {
		t.Fatalf("on step %d", w.m.tabs.Active)
	}
	w.has("Printers skipped", "Updates skipped")
	w.press("enter")
	if f.saves != 0 || len(f.cfg.Printers) != 0 || f.cfg.AutoUpdate != nil {
		t.Errorf("saved %d: %+v", f.saves, f.cfg)
	}
}

// Running init again starts from the current settings: a printer in the
// config keeps its address and code, and is not asked for them.
func TestRunningAgainStartsFromTheCurrentSettings(t *testing.T) {
	f := newFake()
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.99", AccessCode: accessCode, CertSHA256: certA}}
	ch := "pre-release"
	f.cfg.UpdateChannel = ch
	w := open(t, f, 100, 50)
	w.press("2")
	w.has("Bench P1S 192.168.1.99")
	w.press("enter")
	if w.m.prompt != nil {
		t.Fatalf("asked again: %s", w.m.prompt.label)
	}
	w.has("Certificate trusted", "Access code accepted")
	w.press("esc", "5")
	w.has("Channel pre-release")
}

func serviceManaged() control.Service {
	return control.Service{Manager: service.Systemd, Unit: "layerdeck.service", State: service.Managed, Path: "/home/me/.config/systemd/user/layerdeck.service", Running: true}
}

func TestFailedIsABadCheck(t *testing.T) {
	if Failed([]Check{{Level: style.Warn}}) || !Failed([]Check{{Level: style.Good}, {Level: style.Bad}}) {
		t.Error("Failed")
	}
}

// A watcher's failure from before the apply is not its result: init
// waits for the daemon to take the new settings.
func TestApplyWaitsOutAStaleWatcherState(t *testing.T) {
	f := newFake()
	f.daemon = &control.Status{Daemon: control.Running, Listener: control.Part{State: "connected"},
		Printers: []control.Part{{Name: "printer/" + serial, State: watcher.StateNoAddress, Since: t0.Add(-time.Hour).Format(time.RFC3339)}}}
	calls := 0
	f.onStatus = func(st *control.Status) {
		if calls++; calls == 4 {
			st.Printers[0] = control.Part{Name: "printer/" + serial, State: watcher.StateConnected, Since: t0.Add(time.Second).Format(time.RFC3339)}
		}
	}
	w := open(t, f, 100, 60)
	w.press("2", "enter", accessCode, "enter", "y", "esc", "down", "space", "3", "s", "6", "enter")
	w.has("Bench connected")
	// A failure that comes after the apply started is its result.
	f = newFake()
	f.daemon = &control.Status{Daemon: control.Running, Listener: control.Part{State: "connected"},
		Printers: []control.Part{{Name: "printer/" + serial, State: watcher.StateAccessRefused, Detail: "the printer refused the LAN access code",
			Since: t0.Add(time.Second).Format(time.RFC3339)}}}
	w = open(t, f, 100, 60)
	w.press("2", "enter", accessCode, "enter", "y", "esc", "down", "space", "3", "s", "6", "enter")
	w.has("Bench access refused: the printer refused the LAN access code", "Done, with a step that failed")
}

// A view longer than the terminal scrolls, and says so; a list keeps its
// selected row in sight instead.
func TestALongViewScrolls(t *testing.T) {
	f := newFake()
	f.prober.down["192.168.1.50:8883"] = true
	f.prober.down["192.168.1.50:990"] = true
	w := open(t, f, 40, 30)
	w.press("2", "enter", accessCode, "enter")
	if strings.Contains(w.text(), "Developer Mode") || !strings.Contains(w.text(), "↑↓ scroll") {
		t.Fatalf("the view fits, or does not say it scrolls:\n%s", w.view())
	}
	for range 60 {
		w.press("down")
	}
	w.has("Developer Mode under LAN Only Mode")
	if w.m.scroll != w.m.maxScroll() {
		t.Errorf("scrolled past the end: %d of %d", w.m.scroll, w.m.maxScroll())
	}
	end := w.m.scroll
	w.press("up")
	if w.m.scroll != end-1 {
		t.Errorf("one line up: %d, from %d", w.m.scroll, end)
	}
	w.press("esc")
	if w.m.scroll != 0 {
		t.Errorf("the list kept the scroll")
	}
}

// Two new certificates that differ are two questions, each showing its
// own fingerprint: one yes pins only the certificate it showed.
func TestEachNewCertificateIsAskedAboutOnItsOwn(t *testing.T) {
	f := newFake()
	f.prober.cert["192.168.1.50:990"] = certB
	w := open(t, f, 100, 50)
	w.press("2", "enter", accessCode, "enter")
	w.has("Certificate 1 of 2", "port 8883 (MQTT)", "sha256 "+certA, "Trust it?")
	if strings.Contains(w.text(), certB) {
		t.Errorf("the first question shows the FTPS certificate:\n%s", w.view())
	}
	w.press("y")
	w.has("Certificate 2 of 2", "port 990 (FTPS, plate previews)", "sha256 "+certB)
	w.press("n")
	if p := w.m.st.Printers.Rows[0]; p.NewPin != certA || p.NewFTPSPin != "" {
		t.Errorf("pins %q %q", p.NewPin, p.NewFTPSPin)
	}
	w.has("Certificate trusted", "FTPS cert The printer presents a certificate with sha256 "+certB+". Nothing is pinned for it yet. Plate previews are not read from it yet.", "Access code accepted")
	// No to the MQTT one, yes to the FTPS one: only the FTPS one is pinned.
	w = open(t, newFakeWith(func(f *fake) { f.prober.cert["192.168.1.50:990"] = certB }), 100, 50)
	w.press("2", "enter", accessCode, "enter", "n", "y")
	if p := w.m.st.Printers.Rows[0]; p.NewPin != "" || p.NewFTPSPin != certB {
		t.Errorf("pins %q %q", p.NewPin, p.NewFTPSPin)
	}
	w.has("Access code not checked: the certificate is not trusted yet")
}

// One certificate on both ports is one question, and it says so.
func TestOneCertificateOnBothPortsIsOneQuestion(t *testing.T) {
	w := open(t, newFake(), 100, 50)
	w.press("2", "enter", accessCode, "enter")
	w.has("on both ports (MQTT 8883 and FTPS 990)", "One yes trusts it for both.")
	if strings.Contains(w.text(), "1 of") {
		t.Errorf("one certificate asked as several:\n%s", w.view())
	}
	w.press("y")
	if p := w.m.st.Printers.Rows[0]; p.NewPin != certA || p.NewFTPSPin != "" {
		t.Errorf("pins %q %q", p.NewPin, p.NewFTPSPin)
	}
	if w.m.ask != nil {
		t.Errorf("asked again: %s", w.m.ask.question)
	}
}

// t after a reset asks about each certificate presented, showing each.
func TestTrustingAgainAsksAboutEachCertificate(t *testing.T) {
	f := newFake()
	f.prober.cert["192.168.1.50:990"] = certB
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode,
		CertSHA256: strings.Repeat("ef", 32)}}
	w := open(t, f, 100, 50)
	w.press("2", "enter")
	if w.m.ask != nil {
		t.Fatalf("a changed certificate was asked about without t: %s", w.m.ask.question)
	}
	w.press("t")
	w.has("Certificate 1 of 2", "different certificate", "sha256 "+certA, "only if you replaced or reset it")
	w.press("y")
	w.has("Certificate 2 of 2", "sha256 "+certB)
	w.press("y")
	if p := w.m.st.Printers.Rows[0]; p.NewPin != certA || p.NewFTPSPin != certB {
		t.Errorf("pins %q %q", p.NewPin, p.NewFTPSPin)
	}
	w.has("Access code accepted")
}

// With a CA file the certificate is checked against it before it shows
// as good; a failure shows under Certificate with its fix, and the code
// is not sent.
func TestACAFileIsCheckedBeforeTheCertificateShowsGood(t *testing.T) {
	ca := "/etc/layerdeck/bambu-ca.pem"
	setup := func(f *fake) {
		f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode, CAFile: ca}}
	}
	f := newFakeWith(setup)
	w := open(t, f, 100, 50)
	w.press("2", "enter")
	w.has("Certificate checked against the CA file "+ca, "Access code accepted")
	if got := strings.Join(f.prober.verified, ","); got != "8883 "+ca+",990 "+ca {
		t.Errorf("CA checks %q", got)
	}
	f = newFakeWith(setup)
	f.prober.ca["192.168.1.50:8883"] = fmt.Errorf("%w for printer %s: its certificate is not signed by %s: x509: unknown authority", driver.ErrCAFile, serial, ca)
	w = open(t, f, 100, 50)
	w.press("2", "enter")
	w.has("Certificate the CA file check failed for printer "+serial+": its certificate is not signed by "+ca,
		"fix Point ca_file in the config at the CA that signed this printer's certificate",
		"Access code not checked: the certificate failed the check against the CA file")
	if len(f.prober.checked) != 0 || w.m.ask != nil {
		t.Errorf("the code was tried (%q) or a pin offered", f.prober.checked)
	}
	f = newFakeWith(setup)
	f.prober.ca["192.168.1.50:8883"] = fmt.Errorf("%w: the certificate at 192.168.1.50 names %q, not serial %s", driver.ErrWrongPrinter, "OTHER", serial)
	w = open(t, f, 100, 50)
	w.press("2", "enter")
	w.has("names \"OTHER\", not serial "+serial, "fix Something else answers at 192.168.1.50")
}

// A server that forgets every code at its first claim stops the link
// after a few codes, with the reason and what to check.
func TestLinkingStopsWhenTheServerForgetsEveryCode(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	w := open(t, f, 100, 50)
	d := w.m.d
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) {
		return "", &api.HTTPError{Status: 404}
	}
	w.m.d = d
	w.press("enter")
	w.has("The server forgot 3 link codes in a row", "Check that https://api.layerdeck.net is your Layerdeck server")
	if f.started != LostCodes || w.m.link != nil {
		t.Errorf("%d codes started, link %v", f.started, w.m.link)
	}
}

// A link code or page with terminal sequences is refused, not shown.
func TestALinkWithTerminalSequencesIsRefused(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	w := open(t, f, 100, 50)
	d := w.m.d
	d.StartLink = func(_ context.Context, cfg *config.Config) (config.PendingLink, string, error) {
		p := config.PendingLink{Code: "AB\x1b]52;c;eA==\x07", ClaimSecret: "s"}
		return p, "https://www.layerdeck.net/link\x1b]0;x\x07", nil
	}
	w.m.d = d
	w.press("enter")
	w.has("Could not start a link: the server's link code or page holds characters a terminal would act on.")
	if strings.Contains(w.view(), "\x1b]") {
		t.Errorf("the sequence reached the screen")
	}
}

// l looks again and keeps this run's work: a typed access code, a
// trusted certificate, a typed address and the choices, by serial; a
// check that ends for a printer no longer listed is dropped.
func TestLookingAgainKeepsThisRunsWork(t *testing.T) {
	f := newFake()
	f.remote[1].LocalIP = ""
	w := open(t, f, 100, 50)
	w.press("2", "enter", accessCode, "enter", "y", "esc")
	w.press("down", "a", "192.168.1.61", "enter", "space") // Office: typed address, then not chosen
	f.mu.Lock()
	f.remote = []Remote{f.remote[2], f.remote[1], f.remote[0]} // another order
	f.mu.Unlock()
	w.press("l")
	rows := w.m.st.Printers.Rows
	i := slices.IndexFunc(rows, func(p Printer) bool { return p.Serial == serial })
	j := slices.IndexFunc(rows, func(p Printer) bool { return p.Serial == serial2 })
	if i < 0 || j < 0 {
		t.Fatalf("rows %+v", rows)
	}
	if p := rows[i]; p.Code != accessCode || p.NewPin != certA || len(p.Checks) == 0 || !p.Chosen {
		t.Errorf("Bench lost its work: %+v", p)
	}
	if p := rows[j]; p.Address != "192.168.1.61" || p.Chosen {
		t.Errorf("Office lost its address or choice: %+v", p)
	}
	// A check for a printer that is gone changes nothing and does not panic.
	before := fmt.Sprintf("%+v", w.m.st.Printers.Rows)
	w.feed(inspectedMsg{serial: "01P00A000000077", in: Inspection{MQTTCert: certB}})
	w.feed(verifiedMsg{serial: "01P00A000000077", checks: []Check{{Name: "x"}}})
	if after := fmt.Sprintf("%+v", w.m.st.Printers.Rows); after != before || w.m.ask != nil {
		t.Errorf("a gone printer's check changed the rows")
	}
}

// /v1/bridge/me answering 404 (the account left the workspace) offers to
// link again, as a rejected token does.
func TestAnAccountTheServerNoLongerKnowsIsLinkedAgain(t *testing.T) {
	f := newFake()
	f.meStatus = 404
	w := open(t, f, 100, 50)
	w.has("The server no longer knows this computer's account", "Enter links it again")
	if strings.Contains(w.text(), "not checked") {
		t.Errorf("shown as not checked:\n%s", w.view())
	}
	w.press("enter")
	w.has("Linked.")
	if f.started != 1 {
		t.Errorf("%d links started", f.started)
	}
}

// A validation note clears once a valid value is submitted or checks
// run again, instead of reappearing below an accepted check.
func TestStaleNoteClearsAfterValidCodeAndRecheck(t *testing.T) {
	f := newFake()
	w := open(t, f, 100, 50)
	w.press("2", "enter", "enter")
	w.has("That is not an access code.")
	w.press("c", accessCode, "enter", "y")
	w.has("Access code accepted")
	if strings.Contains(w.text(), "That is not an access code") || w.m.note != "" {
		t.Errorf("stale code error remained after valid code:\n%s", w.view())
	}
	w.press("c", "bad code", "enter")
	w.has("That is not an access code.")
	w.press("enter")
	w.has("Access code accepted")
	if strings.Contains(w.text(), "That is not an access code") || w.m.note != "" {
		t.Errorf("stale code error remained after recheck:\n%s", w.view())
	}
}

// Setup status dots reflect running managed services and failed printer
// checks in the summary.
func TestSetupDotsReflectServiceAndSummaryState(t *testing.T) {
	f := newFake()
	f.svc = serviceManaged()
	m := New(f.deps(), true, waits)
	w := &wizard{t: t, m: m}
	w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
	w.do(w.m.Init())
	w.press("3")
	if !strings.Contains(w.m.Render(), w.m.s.Mark(style.Good)+" Service") {
		t.Errorf("running managed service not green:\n%s", w.m.Render())
	}

	// A chosen printer with a failed check gets a warning dot in the Apply summary.
	f = newFake()
	f.prober.down["192.168.1.50:8883"] = true
	m = New(f.deps(), true, waits)
	w = &wizard{t: t, m: m}
	w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
	w.do(w.m.Init())
	w.press("2", "enter", accessCode, "enter", "esc", "6")
	if !strings.Contains(w.m.Render(), w.m.s.Mark(style.Warn)+" Printers") {
		t.Errorf("failed printer check not warned in summary:\n%s", w.m.Render())
	}
}

// In the interactive wizard, a pre-approved LAYERDECK_LINK_TOKEN links
// immediately on load without opening a browser; an expired one falls back
// cleanly with a warning note; an already-linked computer skips claiming.
func TestWizardClaimsPreapprovedLinkToken(t *testing.T) {
	secret := strings.Repeat("b2", 32)
	linkTok := "WXYZ6789." + secret

	// 1. Unlinked computer: claims automatically on open.
	f := newFake()
	f.cfg.Token = ""
	d := f.deps()
	d.LinkToken = linkTok
	w := &wizard{t: t, m: New(d, false, waits)}
	w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
	w.do(w.m.Init())
	w.has("Linked.", "Account maker@example.com, workspace Workshop", "This computer is linked.")
	if f.started != 0 {
		t.Errorf("StartLink called %d times, want 0", f.started)
	}
	if strings.Contains(w.view(), secret) {
		t.Errorf("wizard view leaked link token secret:\n%s", w.view())
	}

	// 2. Expired token: warns and leaves Step 1 ready for normal browser link.
	f = newFake()
	f.cfg.Token = ""
	d = f.deps()
	d.LinkToken = linkTok
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) {
		return "", &api.HTTPError{Status: 410}
	}
	w = &wizard{t: t, m: New(d, false, waits)}
	w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
	w.do(w.m.Init())
	w.has("That setup token expired or was already used. Press enter to link in your browser.", "Account not linked yet")
	if strings.Contains(w.view(), secret) {
		t.Errorf("wizard fallback leaked secret:\n%s", w.view())
	}

	// 3. Already linked: does not claim the link token.
	f = newFake()
	d = f.deps()
	d.LinkToken = linkTok
	claimed := 0
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) {
		claimed++
		return "", nil
	}
	w = &wizard{t: t, m: New(d, false, waits)}
	w.feed(tea.WindowSizeMsg{Width: 100, Height: 40})
	w.do(w.m.Init())
	if claimed != 0 {
		t.Errorf("claimed %d times on an already-linked computer, want 0", claimed)
	}
}
