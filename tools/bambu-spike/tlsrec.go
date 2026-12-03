package main

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// handshake is what one TLS handshake showed. The full fingerprint is kept
// for comparisons only; the report carries its first 16 hex digits.
type handshake struct {
	Label       string `json:"label"`
	Version     string `json:"tls_version"`
	Cipher      string `json:"cipher"`
	Resumed     bool   `json:"resumed"`
	CertSHA     string `json:"cert_sha256_prefix"`
	Subject     string `json:"subject_cn"`
	Issuer      string `json:"issuer_cn"`
	NotAfter    string `json:"not_after"`
	PinMismatch bool   `json:"pin_mismatch,omitempty"`
	full        string
}

func (h handshake) String() string {
	return fmt.Sprintf("%s, %s, certificate sha256 %s…, subject %q, issuer %q, valid until %s",
		h.Version, h.Cipher, h.CertSHA, h.Subject, h.Issuer, h.NotAfter)
}

// recorder keeps every handshake the spike's connections make.
type recorder struct {
	mu   sync.Mutex
	seen []handshake
}

// config returns a TLS config that records each handshake under label and,
// when pin is set, refuses a certificate whose SHA-256 differs. It checks in
// VerifyConnection, which also runs on a resumed handshake (the FTPS data
// channel), unlike VerifyPeerCertificate.
func (r *recorder) config(label, pin string, legacy bool) *tls.Config {
	cfg := &tls.Config{
		InsecureSkipVerify: true, // the printer's certificate is self-issued; it is pinned below instead
		MinVersion:         tls.VersionTLS12,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the printer presented no certificate")
			}
			h := describe(label, cs, cs.PeerCertificates[0])
			h.PinMismatch = pin != "" && !strings.EqualFold(pin, h.full)
			r.mu.Lock()
			r.seen = append(r.seen, h)
			r.mu.Unlock()
			if h.PinMismatch {
				return fmt.Errorf("the certificate (sha256 %s…) is not the pinned one", h.CertSHA)
			}
			return nil
		},
	}
	if legacy {
		for _, s := range tls.CipherSuites() {
			cfg.CipherSuites = append(cfg.CipherSuites, s.ID)
		}
		for _, s := range tls.InsecureCipherSuites() {
			cfg.CipherSuites = append(cfg.CipherSuites, s.ID)
		}
	}
	return cfg
}

func describe(label string, cs tls.ConnectionState, leaf *x509.Certificate) handshake {
	sum := sha256.Sum256(leaf.Raw)
	full := hex.EncodeToString(sum[:])
	return handshake{
		Label:    label,
		Version:  tls.VersionName(cs.Version),
		Cipher:   tls.CipherSuiteName(cs.CipherSuite),
		Resumed:  cs.DidResume,
		CertSHA:  full[:16],
		Subject:  leaf.Subject.CommonName,
		Issuer:   leaf.Issuer.CommonName,
		NotAfter: leaf.NotAfter.UTC().Format(time.DateOnly),
		full:     full,
	}
}

// first is the first handshake under label: the control connection.
func (r *recorder) first(label string) (handshake, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.seen {
		if h.Label == label {
			return h, true
		}
	}
	return handshake{}, false
}

func (r *recorder) resumed(label string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, h := range r.seen {
		if h.Label == label && h.Resumed {
			return true
		}
	}
	return false
}

// count is how many handshakes were recorded under label.
func (r *recorder) count(label string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, h := range r.seen {
		if h.Label == label {
			n++
		}
	}
	return n
}

func (r *recorder) all() []handshake {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]handshake(nil), r.seen...)
}

// certCheck compares the FTPS certificate with the MQTT one: Python accepts
// the FTPS server when it presents the pinned MQTT certificate, and asks to
// pin it separately (ftps_cert_sha256) when it does not.
func certCheck(rec *recorder) check {
	c := check{ID: "ftps.cert", Status: info}
	m, okM := rec.first("mqtt")
	f, okF := rec.first("ftps")
	switch {
	case !okM || !okF:
		c.Status, c.Detail = skip, "needs both an MQTT and an FTPS handshake"
	case m.full == f.full:
		c.Detail = "the FTPS server presents the MQTT certificate: one pin covers both"
	default:
		c.Detail = "the FTPS certificate differs from the MQTT one: the driver pins it separately (ftps_cert_sha256)"
	}
	return c
}
