package bambu

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"

	"github.com/layerdeck/bambu-mqtt"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// trust checks the printer's certificate during the handshake, before the
// access code is sent: against the pin, or against a CA file and the
// serial as its common name (Python 1.6.13's open_tls and
// trust_certificate). It keeps the first refusal, which paho wraps beyond
// recognition.
type trust struct {
	mu  sync.Mutex
	err error
}

func (t *trust) refused() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}

func (t *trust) refuse(err error) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.err == nil {
		t.err = err
	}
	return err
}

// fingerprint is the SHA-256 of a certificate's DER, in lower-case hex.
func fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// config is the TLS config for one printer: TLS 1.2 or later (the spike
// found 1.3 on MQTT and 1.2 on FTPS), the serial as the server name, as
// Bambu Studio sends it, and pins are the fingerprints to accept (an empty
// one is no pin).
func (t *trust) config(p driver.Printer, pins ...string) (*tls.Config, error) {
	cfg := bambu.DefaultTLSConfig()
	cfg.ServerName = p.Serial
	var roots *x509.CertPool
	caFile := config.SecretPath(p.CAFile) // "~/" as in access_code_file
	if p.CAFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			// The path is in the message once: a PathError would repeat it.
			if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
				err = pe.Err
			}
			return nil, fmt.Errorf("%w for printer %s: cannot read %s: %w", driver.ErrCAFile, p.Serial, caFile, err)
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%w for printer %s: %s holds no PEM certificate", driver.ErrCAFile, p.Serial, caFile)
		}
	}
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return t.refuse(errors.New("the printer presented no certificate"))
		}
		leaf := cs.PeerCertificates[0]
		got := fingerprint(leaf)
		if roots != nil {
			inter := x509.NewCertPool()
			for _, c := range cs.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			if _, err := leaf.Verify(x509.VerifyOptions{
				Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny},
			}); err != nil {
				return t.refuse(fmt.Errorf("%w for printer %s: its certificate is not signed by %s: %w",
					driver.ErrCAFile, p.Serial, caFile, err))
			}
			if leaf.Subject.CommonName != p.Serial {
				return t.refuse(fmt.Errorf("%w: the certificate at %s names %q, not serial %s",
					driver.ErrWrongPrinter, p.Address, leaf.Subject.CommonName, p.Serial))
			}
			return nil
		}
		pinned := false
		for _, pin := range pins {
			if pin == "" {
				continue
			}
			if strings.EqualFold(pin, got) {
				return nil
			}
			pinned = true
		}
		if !pinned {
			return t.refuse(&driver.TrustError{Err: driver.ErrNotTrusted, Presented: got})
		}
		return t.refuse(&driver.TrustError{Err: driver.ErrCertificateChanged, Presented: got})
	}
	return cfg, nil
}
