package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	lineOut "github.com/layerdeck/cli/internal/out"
)

func headless(t *testing.T, f *fake, args ...string) (string, int) {
	t.Helper()
	return headlessWith(t, f.deps(), args...)
}

func headlessWith(t *testing.T, d Deps, args ...string) (string, int) {
	t.Helper()
	o, help, err := ParseArgs(args)
	if err != nil || help {
		t.Fatalf("%q: %v %v", args, err, help)
	}
	var out bytes.Buffer
	code := Headless(context.Background(), d, o, lineOut.Plain(&out), waits)
	return out.String(), code
}

func contains(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in\n%s", want, got)
		}
	}
}

func codeFile(t *testing.T, code string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(path, []byte(code+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// Every step from flags: linked, a printer with its code in a file and
// its certificate named, the service, updates, then apply.
func TestHeadlessRunsEveryStepFromFlags(t *testing.T) {
	f := newFake()
	f.tests = 6 // status calls before a Test comes: after the daemon and printer steps
	file := codeFile(t, accessCode)
	out, code := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+file,
		"--trust-cert", serial+"="+certA, "--linger", "--auto-update", "--channel", "pre-release", "--wait-test", "30")
	if code != 0 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "1. Account", "ok    Account          maker@example.com, workspace Workshop",
		"2. Printers", "Bench (01P00A000000001) at 192.168.1.50", "ok    Certificate      trusted", "ok    Access code      accepted",
		"Office (01P00A000000002): not chosen", "Garage (01S00C000000009) is on this network but not on your account. Add it at https://www.layerdeck.net/workshop/printers",
		"Prusa is not followed by this client (prusa)",
		"3. Background", "4. Slicer", "/home/me/bin/layerdeck", "Bambu Studio: Prepare",
		"5. Updates", "auto-update on, pre-release channel",
		"6. Apply", "ok    Config           saved", "ok    Service          installed and started", "ok    Daemon           running",
		"ok    Bench            connected", "ok    Test             answered")
	if len(f.cfg.Printers) != 1 {
		t.Fatalf("printers %+v", f.cfg.Printers)
	}
	p := f.cfg.Printers[0]
	if p.AccessCodeFile != file || p.AccessCode != "" || p.CertSHA256 != certA || p.IP != "192.168.1.50" {
		t.Errorf("entry %+v", p)
	}
	if f.cfg.UpdateChannel != "pre-release" || f.cfg.AutoUpdate == nil || !*f.cfg.AutoUpdate {
		t.Errorf("updates %v %q", f.cfg.AutoUpdate, f.cfg.UpdateChannel)
	}
	if !strings.Contains(strings.Join(f.Steps(), ","), "install linger=true") {
		t.Errorf("steps %q", f.Steps())
	}
}

// A headless run changes only what its flags name: auto-update and the
// channel keep the config's values without --auto-update,
// --no-auto-update or --channel.
func TestHeadlessKeepsTheSettingsItWasNotGiven(t *testing.T) {
	on := true
	f := newFake()
	f.cfg.AutoUpdate, f.cfg.UpdateChannel = &on, "pre-release"
	out, _ := headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.AutoUpdate == nil || !*f.cfg.AutoUpdate || f.cfg.UpdateChannel != "pre-release" {
		t.Errorf("auto-update %v, channel %q", f.cfg.AutoUpdate, f.cfg.UpdateChannel)
	}
	contains(t, out, "auto-update on, pre-release channel (as set, --no-auto-update or --channel change it)")
	if strings.Contains(strings.Join(f.Steps(), ","), "install") {
		t.Errorf("--no-service installed: %q", f.Steps())
	}
	// Not set in the config: still not set, which is off.
	f = newFake()
	out, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.AutoUpdate != nil || f.cfg.UpdateChannel != "" {
		t.Errorf("auto-update %v, channel %q", f.cfg.AutoUpdate, f.cfg.UpdateChannel)
	}
	contains(t, out, "auto-update off, stable channel (as set, --auto-update or --channel change it)")
	f = newFake()
	f.cfg.AutoUpdate = &on
	_, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--no-auto-update")
	if f.cfg.AutoUpdate == nil || *f.cfg.AutoUpdate {
		t.Errorf("--no-auto-update: %v", f.cfg.AutoUpdate)
	}
	if _, _, err := ParseArgs([]string{"--auto-update", "--no-auto-update"}); err == nil {
		t.Error("--auto-update with --no-auto-update: no error")
	}
}

// Crash reports are on without --no-crash-reports, which writes false,
// and a config's value is kept unless a flag names one.
func TestHeadlessCrashReportsAreOnUnlessTurnedOff(t *testing.T) {
	f := newFake()
	out, _ := headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.CrashReports != nil || !f.cfg.CrashReportsOn() {
		t.Errorf("crash_reports %v", *f.cfg.CrashReports)
	}
	contains(t, out, "crash reports on (--no-crash-reports turns them off)")
	out, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--no-crash-reports")
	if f.cfg.CrashReports == nil || *f.cfg.CrashReports {
		t.Errorf("--no-crash-reports wrote %v, want false", f.cfg.CrashReports)
	}
	contains(t, out, "crash reports off (--crash-reports turns them on)")
	_, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.CrashReportsOn() {
		t.Error("a run without the flag turned them on")
	}
	_, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--crash-reports")
	if !f.cfg.CrashReportsOn() {
		t.Error("--crash-reports did not turn them on")
	}
	if _, _, err := ParseArgs([]string{"--crash-reports", "--no-crash-reports"}); err == nil {
		t.Error("--crash-reports with --no-crash-reports: no error")
	}
}

// A read-only config that already says everything ends good; one that
// needs a change gets only the lines that change, under their real keys.
func TestHeadlessReadOnlyConfigGetsOnlyWhatChanges(t *testing.T) {
	f := newFake()
	f.readOnly = "it has no write permission for its owner"
	out, code := headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	contains(t, out, "ok    Config           read-only, and nothing in it needs to change")
	out, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--channel", "pre-release")
	contains(t, out, "warn  Config           Nothing was written", `"update_channel": "pre-release"`)
	if strings.Contains(out, `"channel"`) || strings.Contains(out, "auto_update") || strings.Contains(out, "crash_reports") {
		t.Errorf("a line for what does not change, or the wrong key:\n%s", out)
	}
	// Crash reports turned off: the one line to add says false.
	out, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--no-crash-reports")
	contains(t, out, "warn  Config           Nothing was written", `"crash_reports": false`)
	if strings.Contains(out, "update_channel") {
		t.Errorf("a line for what does not change:\n%s", out)
	}
	// A printer already set up as it would be: nothing to change.
	f = newFake()
	f.readOnly = "it has no write permission for its owner"
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: certA}}
	out, code = headless(t, f, "--non-interactive", "--printer", serial, "--no-service")
	if code != 0 || !strings.Contains(out, "read-only, and nothing in it needs to change") {
		t.Errorf("exit %d:\n%s", code, out)
	}
}

// --access-code-file: an unreadable file, one other users can read, or
// one whose code the printer refuses never replaces a working access
// code; a relative path is kept as an absolute one.
func TestHeadlessAccessCodeFile(t *testing.T) {
	inline := func(f *fake) {
		f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", Name: "Bench", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: certA}}
	}
	missing := filepath.Join(t.TempDir(), "none")
	f := newFakeWith(inline)
	out, code := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+missing, "--no-service")
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  Access code file", "cannot read "+missing)
	if p := f.cfg.Printers[0]; p.AccessCode != accessCode || p.AccessCodeFile != "" {
		t.Errorf("entry %+v", p)
	}
	wrong := codeFile(t, "11111111")
	f = newFakeWith(inline)
	out, _ = headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+wrong, "--no-service")
	contains(t, out, "fail  Access code      The printer did not take the access code", "kept the access code the config has")
	if p := f.cfg.Printers[0]; p.AccessCode != accessCode || p.AccessCodeFile != "" {
		t.Errorf("entry %+v", p)
	}
	if runtime.GOOS != "windows" {
		open := codeFile(t, accessCode)
		if err := os.Chmod(open, 0o644); err != nil {
			t.Fatal(err)
		}
		f = newFakeWith(inline)
		out, code = headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+open, "--no-service")
		if code != 1 {
			t.Errorf("exit %d", code)
		}
		contains(t, out, "fail  Access code file", "other users can read it (mode 0644)", "fix: chmod 600 "+open)
		if p := f.cfg.Printers[0]; p.AccessCode != accessCode || p.AccessCodeFile != "" {
			t.Errorf("entry %+v", p)
		}
	}
	good := codeFile(t, accessCode)
	t.Chdir(filepath.Dir(good))
	f = newFakeWith(inline)
	out, code = headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+filepath.Base(good), "--no-service")
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	if p := f.cfg.Printers[0]; p.AccessCode != "" || p.AccessCodeFile != good {
		t.Errorf("entry %+v, want the file %s", p, good)
	}
}

// --printer for an account printer with no known address does not probe
// anything: it says to give the address and fails that printer's step.
// A serial that is on neither the account nor the network fails too.
func TestHeadlessPrinterWithoutAnAddress(t *testing.T) {
	f := newFake()
	f.remote[1].LocalIP = ""
	out, code := headless(t, f, "--non-interactive", "--printer", serial2, "--no-service")
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  Office", "no address is known", "--printer "+serial2+"=ADDRESS")
	if len(f.prober.reached) != 0 {
		t.Errorf("probed %q", f.prober.reached)
	}
	const unknown = "01P00A000000099"
	f = newFake()
	out, code = headless(t, f, "--non-interactive", "--printer", unknown, "--no-service")
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  "+unknown, "is not on your account, and no printer with that serial was heard on this network")
	if len(f.prober.reached) != 0 {
		t.Errorf("probed %q", f.prober.reached)
	}
}

// A server that answers 404 to every claim ends with a clear error after
// a few codes, waiting between them; codes that expire one after another
// stay within --link-wait.
func TestHeadlessLinkingStopsOnEndlessExpiries(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	d := f.deps()
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) {
		return "", &api.HTTPError{Status: 404}
	}
	out, _ := headlessWith(t, d, "--non-interactive", "--skip", "printers,background,updates")
	contains(t, out, "The server forgot 3 link codes in a row", "fail  Account")
	if f.started != 3 {
		t.Errorf("%d codes started", f.started)
	}
	if waited := f.now.Sub(t0); waited < 3*ClaimEvery {
		t.Errorf("waited %s between claims", waited)
	}
	// Each code pending once, then expired: the deadline still holds.
	f = newFake()
	f.cfg.Token = ""
	d = f.deps()
	n := 0
	d.Claim = func(context.Context, *config.Config, config.PendingLink) (string, error) {
		if n++; n%2 == 1 {
			return "", nil
		}
		return "", &api.HTTPError{Status: 410}
	}
	out, _ = headlessWith(t, d, "--non-interactive", "--link-wait", "60", "--skip", "printers,background,updates")
	contains(t, out, "Not approved in time.")
	if waited := f.now.Sub(t0); waited > 60*time.Second+ClaimEvery {
		t.Errorf("waited %s, past --link-wait", waited)
	}
}

// A certificate nobody named is not trusted: the code is not sent, and
// the fix is the command that trusts it.
func TestHeadlessNamesTheCommandThatTrustsACertificate(t *testing.T) {
	f := newFake()
	out, _ := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+codeFile(t, accessCode))
	contains(t, out, "Nothing is pinned for it yet. The access code was not sent.",
		"Then run: /home/me/bin/layerdeck init --non-interactive --printer "+serial+" --trust-cert "+serial+"="+certA)
	if len(f.prober.checked) != 0 {
		t.Errorf("the code was tried: %q", f.prober.checked)
	}
}

// A changed certificate needs --repin as well as its name.
func TestHeadlessRepinsOnlyWithRepin(t *testing.T) {
	f := newFake()
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: certB}}
	out, code := headless(t, f, "--non-interactive", "--printer", serial, "--trust-cert", serial+"="+certA)
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  Certificate", "--trust-cert "+serial+"="+certA+" --repin")
	f2 := newFake()
	f2.cfg.Printers = f.cfg.Printers
	f2.cfg.Printers[0].CertSHA256 = certB
	out, _ = headless(t, f2, "--non-interactive", "--printer", serial, "--trust-cert", serial+"="+certA, "--repin")
	contains(t, out, "ok    Certificate", "ok    Access code      accepted")
	if f2.cfg.Printers[0].CertSHA256 != certA {
		t.Errorf("pin %s", f2.cfg.Printers[0].CertSHA256)
	}
}

// A failing apply step says its fix, the others still run, and the exit
// status is 1.
func TestHeadlessAFailingStep(t *testing.T) {
	f := newFake()
	f.installErr = errors.New("systemctl --user is not available")
	out, code := headless(t, f, "--non-interactive", "--skip", "printers")
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  Service          Could not install it: systemctl --user is not available",
		"warn  Daemon           not running", "note  Test             skipped")
}

// A read-only config gets its lines; nothing is written.
func TestHeadlessReadOnlyConfig(t *testing.T) {
	f := newFake()
	f.readOnly = "it has no write permission for its owner"
	out, _ := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+codeFile(t, accessCode),
		"--trust-cert", serial+"="+certA)
	contains(t, out, "warn  Config           Nothing was written", `"access_code_file": "`, `"cert_sha256": "`+certA+`"`)
	if f.saves != 0 {
		t.Errorf("saved %d", f.saves)
	}
}

// Not linked: a link with its code and page, approved, then the account.
func TestHeadlessLinks(t *testing.T) {
	f := newFake()
	f.cfg.Token = ""
	f.claims = 2
	out, _ := headless(t, f, "--non-interactive", "--skip", "printers,background,updates")
	contains(t, out, "Approve this computer: open https://www.layerdeck.net/link?code=ABCD-0001 where you are signed in", "the code ABCD-0001",
		"ok    Account          maker@example.com, workspace Workshop")
	if f.cfg.Token != newToken {
		t.Errorf("token not saved")
	}
	// Never approved: it says how long it waited and what to do.
	f = newFake()
	f.cfg.Token = ""
	f.claims = 1 << 30
	out, _ = headless(t, f, "--non-interactive", "--link-wait", "20", "--skip", "printers,background,updates")
	contains(t, out, "Not approved in time.", "Approve the code, then run: /home/me/bin/layerdeck init")
}

// Another server is linked through link --server.
func TestHeadlessOtherServer(t *testing.T) {
	f := newFake()
	out, _ := headless(t, f, "--non-interactive", "--server", "https://layerdeck.example.org", "--skip", "printers,background,updates")
	if f.linkServer != "https://layerdeck.example.org" {
		t.Errorf("link --server %q", f.linkServer)
	}
	contains(t, out, "1. Account")
}

func TestHeadlessUntestedPlatform(t *testing.T) {
	f := newFake()
	d := f.deps()
	d.GOOS = "darwin"
	o, _, _ := ParseArgs([]string{"--non-interactive", "--skip", "account,printers,background,slicer,updates"})
	var out bytes.Buffer
	Headless(context.Background(), d, o, lineOut.Plain(&out), waits)
	contains(t, out.String(), "note: Not yet tested on a real Mac. It may not work. Please report what happens.")
}

func TestParseArgsRefusesSecretsAndBadValues(t *testing.T) {
	for _, args := range [][]string{
		{"--access-code", serial + "=" + accessCode}, {"--token", token}, {"--skip", "everything"}, {"--channel", "beta"},
		{"--printer", "bad serial!"}, {"--trust-cert", "nope"}, {"--server", "http://plain.example.org"}, {"--wait-test", "-1"},
		{"--printer"}, {"--frobnicate"},
	} {
		if _, _, err := ParseArgs(args); err == nil {
			t.Errorf("%q: no error", args)
		} else if strings.Contains(err.Error(), accessCode) || strings.Contains(err.Error(), token) {
			t.Errorf("%q: the error repeats the secret: %v", args, err)
		}
	}
	o, help, err := ParseArgs([]string{"--printer", serial + "=10.0.0.5", "--wait-test=15", "--skip", "slicer,updates"})
	if err != nil || help || o.Printers[serial] != "10.0.0.5" || o.WaitTest != 15*time.Second || !o.Skip[StepSlicer] || !o.Skip[StepUpdates] {
		t.Errorf("%+v %v %v", o, help, err)
	}
	if _, help, _ := ParseArgs([]string{"--help"}); !help {
		t.Error("--help")
	}
}

// --trust-cert trusts only the fingerprints it names: an FTPS certificate
// that differs from the MQTT one needs its own.
func TestHeadlessTrustsOnlyTheCertificatesNamed(t *testing.T) {
	f := newFake()
	f.prober.cert["192.168.1.50:990"] = certB
	file := codeFile(t, accessCode)
	out, _ := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+file, "--trust-cert", serial+"="+certA)
	contains(t, out, "ok    Certificate      trusted", "warn  FTPS cert", "sha256 "+certB,
		"--trust-cert "+serial+"="+certB, "ok    Access code      accepted")
	if p := f.cfg.Printers[0]; p.CertSHA256 != certA || p.FTPSCertSHA256 != "" {
		t.Errorf("pins %q %q", p.CertSHA256, p.FTPSCertSHA256)
	}
	f = newFake()
	f.prober.cert["192.168.1.50:990"] = certB
	_, _ = headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+file,
		"--trust-cert", serial+"="+certA, "--trust-cert", serial+"="+certB)
	if p := f.cfg.Printers[0]; p.CertSHA256 != certA || p.FTPSCertSHA256 != certB {
		t.Errorf("pins %q %q", p.CertSHA256, p.FTPSCertSHA256)
	}
}

// A CA file that does not sign the printer's certificate fails the
// printer's step, and offers no --trust-cert (a pin would not help).
func TestHeadlessChecksACAFile(t *testing.T) {
	f := newFake()
	f.cfg.Printers = []config.Printer{{Serial: serial, PrinterID: "p1", IP: "192.168.1.50", AccessCode: accessCode, CAFile: "/etc/ca.pem"}}
	f.prober.ca["192.168.1.50:8883"] = errors.New("ca_file for printer " + serial + ": its certificate is not signed by /etc/ca.pem")
	out, code := headless(t, f, "--non-interactive", "--printer", serial)
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	contains(t, out, "fail  Certificate      ca_file for printer "+serial+": its certificate is not signed by /etc/ca.pem")
	if strings.Contains(out, "--trust-cert") {
		t.Errorf("a pin was offered:\n%s", out)
	}
}

// Headless: an account the server no longer knows (404) is linked again.
func TestHeadlessLinksAgainWhenTheAccountIsGone(t *testing.T) {
	f := newFake()
	f.meStatus = 404
	out, _ := headless(t, f, "--non-interactive", "--skip", "printers,background,updates")
	contains(t, out, "The server no longer knows this computer's account", "Approve this computer")
	if f.started != 1 {
		t.Errorf("%d links started", f.started)
	}
}

// Remote update is on without --no-remote-update, which writes false, and
// the line says what it lets the website do.
func TestHeadlessRemoteUpdateIsOnUnlessTurnedOff(t *testing.T) {
	f := newFake()
	out, _ := headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.RemoteUpdate != nil || !f.cfg.RemoteUpdateOn() {
		t.Errorf("remote_update %v", f.cfg.RemoteUpdate)
	}
	contains(t, out, "remote update on, the website can start an update of this computer (--no-remote-update turns it off)")
	out, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service", "--no-remote-update")
	if f.cfg.RemoteUpdate == nil || *f.cfg.RemoteUpdate {
		t.Errorf("--no-remote-update: %v", f.cfg.RemoteUpdate)
	}
	contains(t, out, "remote update off, only this computer starts an update (--remote-update turns it on)")
	if _, _, err := ParseArgs([]string{"--remote-update", "--no-remote-update"}); err == nil {
		t.Error("--remote-update with --no-remote-update: no error")
	}
}

// A pre-approved LAYERDECK_LINK_TOKEN links directly in headless mode without
// starting a browser handoff, never echoes the secret, keeps an existing link,
// and falls back to normal linking when expired or malformed.
func TestHeadlessClaimsPreapprovedLinkToken(t *testing.T) {
	secret := strings.Repeat("a1", 32)
	linkTok := "ABCD2345." + secret

	// 1. Unlinked machine: claims directly without StartLink.
	f := newFake()
	f.cfg.Token = ""
	d := f.deps()
	d.LinkToken = linkTok
	out, code := headlessWith(t, d, "--non-interactive", "--skip", "printers,background,updates")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	contains(t, out, "ok    Account          maker@example.com, workspace Workshop")
	if f.started != 0 {
		t.Errorf("StartLink called %d times, want 0", f.started)
	}
	if f.cfg.Token != newToken {
		t.Errorf("token = %q, want %q", f.cfg.Token, newToken)
	}
	if strings.Contains(out, secret) {
		t.Errorf("output leaked link token secret:\n%s", out)
	}

	// 2. Already linked machine: keeps existing token without claiming.
	f = newFake()
	d = f.deps()
	d.LinkToken = linkTok
	claimed := 0
	origClaim := d.Claim
	d.Claim = func(ctx context.Context, cfg *config.Config, p config.PendingLink) (string, error) {
		claimed++
		return origClaim(ctx, cfg, p)
	}
	out, code = headlessWith(t, d, "--non-interactive", "--skip", "printers,background,updates")
	if code != 0 || claimed != 0 {
		t.Fatalf("already linked: exit %d, claimed %d:\n%s", code, claimed, out)
	}

	// 3. Expired token (410): prints note and falls back to normal StartLink.
	f = newFake()
	f.cfg.Token = ""
	d = f.deps()
	d.LinkToken = linkTok
	first := true
	origClaim = d.Claim
	d.Claim = func(ctx context.Context, cfg *config.Config, p config.PendingLink) (string, error) {
		if first {
			first = false
			return "", &api.HTTPError{Status: 410}
		}
		return origClaim(ctx, cfg, p)
	}
	out, code = headlessWith(t, d, "--non-interactive", "--skip", "printers,background,updates")
	if code != 0 {
		t.Fatalf("expired fallback exit %d:\n%s", code, out)
	}
	contains(t, out, "That setup token expired or was already used. Starting a normal link instead.", "Approve this computer")
	if f.started != 1 {
		t.Errorf("StartLink called %d times on fallback, want 1", f.started)
	}
	if strings.Contains(out, secret) {
		t.Errorf("fallback output leaked secret:\n%s", out)
	}

	// 4. Malformed token: prints note and falls back without calling Claim on it.
	f = newFake()
	f.cfg.Token = ""
	d = f.deps()
	d.LinkToken = "not-a-valid-token"
	out, code = headlessWith(t, d, "--non-interactive", "--skip", "printers,background,updates")
	if code != 0 {
		t.Fatalf("malformed fallback exit %d:\n%s", code, out)
	}
	contains(t, out, "That setup token is not valid. Starting a normal link instead.", "Approve this computer")
	if strings.Contains(out, "not-a-valid-token") {
		t.Errorf("fallback output echoed malformed token:\n%s", out)
	}
}
