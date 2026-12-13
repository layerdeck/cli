package setup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
)

func headless(t *testing.T, f *fake, args ...string) (string, int) {
	t.Helper()
	o, help, err := ParseArgs(args)
	if err != nil || help {
		t.Fatalf("%q: %v %v", args, err, help)
	}
	var out bytes.Buffer
	code := Headless(context.Background(), f.deps(), o, &out, waits)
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
	contains(t, out, "1. Account", "ok    Account          maker@example.com · workspace Workshop",
		"2. Printers", "Bench (01P00A000000001) at 192.168.1.50", "ok    Certificate      trusted", "ok    Access code      accepted",
		"Office (01P00A000000002): not chosen", "Garage (01S00C000000009) is on this network but not on your account; add it at https://www.layerdeck.net/workshop/printers",
		"Prusa is not followed by this client (prusa)",
		"3. Background", "4. Slicer", "/home/me/bin/layerdeck", "Bambu Studio: Prepare",
		"5. Updates", "auto-update on · pre-release channel",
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

// Headless, auto-update stays off unless --auto-update.
func TestHeadlessKeepsAutoUpdateOff(t *testing.T) {
	f := newFake()
	_, _ = headless(t, f, "--non-interactive", "--skip", "printers", "--no-service")
	if f.cfg.AutoUpdate == nil || *f.cfg.AutoUpdate {
		t.Errorf("auto-update %v", f.cfg.AutoUpdate)
	}
	if strings.Contains(strings.Join(f.Steps(), ","), "install") {
		t.Errorf("--no-service installed: %q", f.Steps())
	}
}

// A certificate nobody named is not trusted: the code is not sent, and
// the fix is the command that trusts it.
func TestHeadlessNamesTheCommandThatTrustsACertificate(t *testing.T) {
	f := newFake()
	out, _ := headless(t, f, "--non-interactive", "--printer", serial, "--access-code-file", serial+"="+codeFile(t, accessCode))
	contains(t, out, "Nothing is pinned for it yet, so the access code was not sent.",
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
		"ok    Account          maker@example.com · workspace Workshop")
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
	Headless(context.Background(), d, o, &out, waits)
	contains(t, out.String(), "note: Not yet tested on a real Mac. It may not work; please report what happens.")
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
