package ams

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// connect opens the one-shot connection to the entry's printer, deciding
// trust as Python's trust_certificate: with a CA file the chain and the
// serial decide; else a pinned certificate must match unless --repin, and
// a new or changed one is trusted when --trust-new-cert names it or a
// person says so at a terminal. All before the access code is sent. The
// new pin is saved and a running daemon told, so its watcher reconnects.
func (r *runner) connect(ctx context.Context, entry config.Printer) (*bambu.Conn, error) {
	dp, err := r.driverPrinter(entry)
	if err != nil {
		return nil, err
	}
	if dp.CAFile == "" && r.o.repin {
		dp.CertSHA256 = "" // a pinned certificate is decided on again, once
	}
	conn, err := r.env.Driver.Open(ctx, dp)
	var trust *driver.TrustError
	if err == nil || dp.CAFile != "" || !errors.As(err, &trust) {
		return conn, r.connectError(entry, dp, err)
	}
	if errors.Is(err, driver.ErrCertificateChanged) {
		return nil, r.connectError(entry, dp, err)
	}
	if !r.trusted(trust.Presented, fmt.Sprintf("Printer %s at %s presents a certificate with sha256", entry.Serial, entry.IP),
		"Only accept it on a network you trust; nothing has been sent yet.", "Trust this printer? [y/N] ") {
		return nil, fmt.Errorf("not trusting the certificate of printer %s (sha256 %s); run this in a terminal to approve it, "+
			"or trust it with: %s", entry.Serial, trust.Presented, trustCommand(entry.Serial, trust.Presented))
	}
	r.pin(ctx, entry.Serial, "cert_sha256", trust.Presented, func(p *config.Printer) { p.CertSHA256 = trust.Presented })
	r.o.repin = false // once: the next printer's certificate is decided on its own
	dp.CertSHA256 = trust.Presented
	conn, err = r.env.Driver.Open(ctx, dp)
	return conn, r.connectError(entry, dp, err)
}

func trustCommand(serial, fingerprint string) string {
	return hint.Command("ams", "--serial", serial, "--trust-new-cert", fingerprint)
}

// trusted says whether the certificate with fingerprint may be trusted:
// --trust-new-cert names it, or a person answers y at a terminal (default
// no) after head, the fingerprint and tail. Without a terminal nobody is
// asked.
func (r *runner) trusted(fingerprint, head, tail, question string) bool {
	if r.o.trustNewCert != "" && strings.EqualFold(r.o.trustNewCert, fingerprint) {
		return true
	}
	if !r.env.Terminal {
		return false
	}
	r.say("%s\n  %s\n%s", head, fingerprint, tail)
	answer := strings.ToLower(strings.TrimSpace(r.ask(question)))
	return answer == "y" || answer == "yes"
}

// ask shows question on stderr and reads one line of the answer; "" at
// the end of the input.
func (r *runner) ask(question string) string { return r.askOn(r.env.Stderr, question) }

// askOn is ask, with the question on out.
func (r *runner) askOn(out io.Writer, question string) string {
	if r.in == nil {
		r.in = bufio.NewReader(r.env.Stdin)
	}
	fmt.Fprint(out, question)
	line, _ := r.in.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// pin saves a trusted fingerprint in the printer's entry and tells a
// running daemon. A config that cannot be written is said, with the line
// to add by hand: this run goes on with the pin.
func (r *runner) pin(ctx context.Context, serial, key, fingerprint string, set func(*config.Printer)) {
	err := config.Update(func(c *config.Config) (bool, error) {
		i := slices.IndexFunc(c.Printers, func(p config.Printer) bool { return p.Serial == serial })
		if i < 0 {
			c.Printers = append(c.Printers, config.Printer{Serial: serial})
			i = len(c.Printers) - 1
		}
		set(&c.Printers[i])
		return true, nil
	})
	if err != nil {
		r.say("%s: the certificate is trusted for this run only: %v; put %s in the entry of printer %s in %s",
			serial, err, config.Line(key, fingerprint), serial, config.Path())
		return
	}
	logx.Warnf("pinned the TLS certificate of printer %s (sha256 %s)", serial, fingerprint)
	r.say("pinned the TLS certificate of printer %s (sha256 %s)", serial, fingerprint)
	r.reloadDaemon(ctx)
}

// connectError says what failed, and what fixes it; nil for nil.
func (r *runner) connectError(entry config.Printer, dp driver.Printer, err error) error {
	serial := entry.Serial
	var trust *driver.TrustError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &trust) && errors.Is(err, driver.ErrCertificateChanged):
		return fmt.Errorf("printer %s at %s presented a different TLS certificate than before (sha256 %s); "+
			"not sending the access code. If you replaced or reset the printer, run: %s",
			serial, entry.IP, trust.Presented, hint.Command("ams", "--serial", serial, "--repin"))
	case errors.As(err, &trust):
		return fmt.Errorf("the certificate of printer %s is not trusted yet (sha256 %s); trust it with: %s",
			serial, trust.Presented, trustCommand(serial, trust.Presented))
	case errors.Is(err, driver.ErrWrongPrinter):
		return fmt.Errorf("%w; check the address of printer %s, or pass the serial of the printer at %s with --serial",
			err, serial, entry.IP)
	case errors.Is(err, driver.ErrCAFile):
		return fmt.Errorf("%w; check that %s holds the CA certificate (PEM) that signed the certificate of printer %s",
			err, config.SecretPath(dp.CAFile), serial)
	case errors.Is(err, driver.ErrAccessRefused):
		return fmt.Errorf("printer %s refused the LAN access code; check the code on the printer's screen and %s",
			serial, codeFix(entry))
	}
	return err
}
