package ams

import (
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
)

// unpinned leaves the fake printer's entry with pin as its pin.
func (w *world) unpinned(pin string) {
	w.t.Helper()
	cfg := w.config()
	cfg.Printers[0].CertSHA256 = pin
	w.save(cfg)
}

// noRequest fails when anything reached the printer's request topic: a
// client that sent the access code would have asked for the full report.
func (w *world) noRequest() {
	w.t.Helper()
	select {
	case raw := <-w.printer.Requests():
		w.t.Errorf("the printer was sent %s", raw)
	default:
	}
}

func TestANewCertificateIsTrustedWithItsFingerprint(t *testing.T) {
	w := newWorld(t)
	w.unpinned("")
	ctl := controltest.Start(t)
	fp := pinOf(w.printer)
	code, _, errOut := w.run(control.Path(), "--serial", w.printer.Serial, "--trust-new-cert", strings.ToUpper(fp))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := w.config().Printers[0].CertSHA256; got != fp {
		t.Errorf("pin %q, want %q", got, fp)
	}
	if ctl.Reloads() == 0 || len(w.api.sent()) != 1 {
		t.Errorf("%d reloads, %d sent", ctl.Reloads(), len(w.api.sent()))
	}
	if !strings.Contains(errOut, "pinned the TLS certificate of printer "+w.printer.Serial+" (sha256 "+fp+")") {
		t.Errorf("stderr %q", errOut)
	}
}

// Without a terminal and without the flag naming it, a new certificate is
// refused before the access code is sent, with the command that trusts it.
func TestANewCertificateIsRefusedWithoutAPerson(t *testing.T) {
	w := newWorld(t)
	w.unpinned("")
	fp := pinOf(w.printer)
	code, out, errOut := w.run("", "--trust-new-cert", strings.Repeat("0", 64))
	want := "not trusting the certificate of printer " + w.printer.Serial + " (sha256 " + fp + "). Run this in a terminal " +
		"to approve it, or trust it with: /opt/ld/layerdeck ams --serial " + w.printer.Serial + " --trust-new-cert " + fp
	if code != 1 || !strings.Contains(errOut, want) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	if w.config().Printers[0].CertSHA256 != "" || len(w.api.sent()) != 0 {
		t.Error("a refused certificate was pinned, or the trays sent")
	}
	w.noRequest()
	w.noSecret(out, errOut)
}

func TestAPersonDecidesAtTheTerminal(t *testing.T) {
	for answer, trusted := range map[string]bool{"y\n": true, "YES\n": true, "\n": false, "n\n": false, "": false} {
		w := newWorld(t)
		w.unpinned("")
		w.tty, w.stdin = true, answer
		code, _, errOut := w.run("")
		fp := pinOf(w.printer)
		if !strings.Contains(errOut, "presents a certificate with sha256\n  "+fp+"\nOnly accept it on a network you trust. "+
			"Nothing has been sent yet.\nTrust this printer? [y/N] ") {
			t.Errorf("%q: the prompt is not in %q", answer, errOut)
		}
		if (code == 0) != trusted || (w.config().Printers[0].CertSHA256 == fp) != trusted {
			t.Errorf("%q: exit %d, pin %q", answer, code, w.config().Printers[0].CertSHA256)
		}
	}
}

// A changed certificate is refused, even with --trust-new-cert, unless
// --repin; --repin decides again on a matching one too.
func TestAChangedCertificateNeedsRepin(t *testing.T) {
	w := newWorld(t)
	old := strings.Repeat("ab", 32)
	w.unpinned(old)
	fp := pinOf(w.printer)
	code, _, errOut := w.run("", "--trust-new-cert", fp)
	want := "printer " + w.printer.Serial + " at 127.0.0.1 presented a different TLS certificate than before (sha256 " + fp +
		"). Not sending the access code. If you replaced or reset the printer, run: /opt/ld/layerdeck ams --serial " +
		w.printer.Serial + " --repin"
	if code != 1 || !strings.Contains(errOut, want) || w.config().Printers[0].CertSHA256 != old {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	w.noRequest()
	if code, _, errOut := w.run("", "--repin", "--trust-new-cert", fp); code != 0 || w.config().Printers[0].CertSHA256 != fp {
		t.Fatalf("--repin: exit %d, stderr %q", code, errOut)
	}
	// --repin with the pin it already has still asks, as Python does.
	if code, _, errOut := w.run("", "--repin"); code != 1 || !strings.Contains(errOut, "not trusting the certificate") {
		t.Errorf("--repin alone: exit %d, stderr %q", code, errOut)
	}
}

// With a CA file, the chain and the serial decide: no pin is needed or
// saved.
func TestACAFileDecidesWithoutAPin(t *testing.T) {
	w := newWorld(t)
	w.unpinned("")
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: w.printer.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := w.run("", "--ca-file", ca); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if w.config().Printers[0].CertSHA256 != "" {
		t.Error("a pin was saved")
	}
	empty := filepath.Join(t.TempDir(), "empty.pem")
	_ = os.WriteFile(empty, []byte("nothing"), 0o600)
	code, _, errOut := w.run("", "--ca-file", empty)
	if code != 1 || !strings.Contains(errOut, "holds no PEM certificate") || !strings.Contains(errOut, "Check that "+empty+" holds the CA certificate") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}
