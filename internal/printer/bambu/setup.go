package bambu

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"time"

	bambumqtt "github.com/layerdeck/bambu-mqtt"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// setupStep bounds each of the setup probes below: a port that answers
// does so within a moment.
const setupStep = 5 * time.Second

// Ports is the printer's MQTT and FTPS ports: 8883 and 990, unless the
// driver overrides them.
func (d *Driver) Ports() (mqtt, ftps string) {
	mqtt, ftps = d.MQTTPort, d.FTPSPort
	if mqtt == "" {
		mqtt = bambumqtt.MQTTPort
	}
	if ftps == "" {
		ftps = bambumqtt.FTPSPort
	}
	return mqtt, ftps
}

// Reach says whether anything answers on port at address: a TCP
// connection, closed at once. Nothing is sent.
func (d *Driver) Reach(ctx context.Context, address, port string) error {
	ctx, cancel := context.WithTimeout(ctx, setupStep)
	defer cancel()
	c, err := d.dialer()(ctx, "tcp", net.JoinHostPort(address, port))
	if err != nil {
		return err
	}
	return c.Close()
}

// Presented is the SHA-256 (lower-case hex) of the certificate the
// printer presents on port, read from a TLS handshake with serial as the
// server name, as the driver sends it. The connection is closed once the
// handshake is done: no access code or anything else is sent, so a
// certificate that is not trusted yet costs nothing. An implicit-TLS port
// (8883, 990) answers this way.
func (d *Driver) Presented(ctx context.Context, address, serial, port string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, setupStep)
	defer cancel()
	raw, err := d.dialer()(ctx, "tcp", net.JoinHostPort(address, port))
	if err != nil {
		return "", err
	}
	defer func() { _ = raw.Close() }()
	cfg := bambumqtt.DefaultTLSConfig()
	cfg.ServerName = serial
	var got string
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the printer presented no certificate")
		}
		got = fingerprint(cs.PeerCertificates[0])
		return nil
	}
	conn := tls.Client(raw, cfg)
	if err := conn.HandshakeContext(ctx); err != nil {
		return "", err
	}
	return got, nil
}

// VerifyCA checks the certificate the printer presents on port as a
// session with caFile does: signed by the CA in caFile, with serial as its
// common name. The connection is closed once the handshake is done, so
// nothing is sent. The error wraps driver.ErrCAFile, and also
// driver.ErrWrongPrinter when the certificate names another serial.
func (d *Driver) VerifyCA(ctx context.Context, address, serial, port, caFile string) error {
	ctx, cancel := context.WithTimeout(ctx, setupStep)
	defer cancel()
	var t trust
	cfg, err := t.config(driver.Printer{Serial: serial, Address: address, CAFile: caFile})
	if err != nil {
		return err
	}
	raw, err := d.dialer()(ctx, "tcp", net.JoinHostPort(address, port))
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	err = tls.Client(raw, cfg).HandshakeContext(ctx)
	if refused := t.refused(); refused != nil {
		return refused
	}
	return err
}
