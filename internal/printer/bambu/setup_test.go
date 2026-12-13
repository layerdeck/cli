package bambu

import (
	"context"
	"encoding/hex"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// The setup probes reach both ports and read the certificate each one
// presents, sending nothing: the fake printer sees no login.
func TestSetupReadsBothPortsCertificates(t *testing.T) {
	p, d, settings := fake(t)
	d.FTPSPort = p.FTPSPort
	mqtt, ftps := d.Ports()
	if mqtt != p.MQTTPort || ftps != p.FTPSPort {
		t.Fatalf("ports %s %s", mqtt, ftps)
	}
	ctx := context.Background()
	for _, port := range []string{mqtt, ftps} {
		if err := d.Reach(ctx, settings.Address, port); err != nil {
			t.Errorf("reach %s: %v", port, err)
		}
		got, err := d.Presented(ctx, settings.Address, settings.Serial, port)
		if err != nil {
			t.Fatalf("presented %s: %v", port, err)
		}
		sum := p.CertificateSHA256()
		if got != hex.EncodeToString(sum[:]) {
			t.Errorf("port %s: %s", port, got)
		}
	}
}

func TestSetupSaysAClosedPort(t *testing.T) {
	_, d, settings := fake(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	if err := d.Reach(context.Background(), settings.Address, port); err == nil {
		t.Error("a closed port answered")
	}
	if _, err := d.Presented(context.Background(), settings.Address, settings.Serial, port); err == nil {
		t.Error("a closed port presented a certificate")
	}
	if m, f := (&Driver{}).Ports(); m != "8883" || f != "990" {
		t.Errorf("default ports %s %s", m, f)
	}
}

// With a CA file the setup probe checks the certificate as a session
// would: signed by the CA, with the serial as its name. It sends nothing.
func TestSetupChecksTheCertificateAgainstACAFile(t *testing.T) {
	p, d, settings := fake(t)
	d.FTPSPort = p.FTPSPort
	mqtt, ftps := d.Ports()
	ctx := context.Background()
	ca := writePEM(t, p.Certificate().Raw)
	for _, port := range []string{mqtt, ftps} {
		if err := d.VerifyCA(ctx, settings.Address, settings.Serial, port, ca); err != nil {
			t.Errorf("port %s: %v", port, err)
		}
	}
	if err := d.VerifyCA(ctx, settings.Address, "OTHER0000000001", mqtt, ca); !errors.Is(err, driver.ErrWrongPrinter) {
		t.Errorf("another serial: %v, want ErrWrongPrinter", err)
	}
	other := writePEM(t, bambutest.New(t).Certificate().Raw)
	if err := d.VerifyCA(ctx, settings.Address, settings.Serial, mqtt, other); !errors.Is(err, driver.ErrCAFile) ||
		errors.Is(err, driver.ErrWrongPrinter) || !strings.Contains(err.Error(), "not signed by") {
		t.Errorf("another CA: %v, want ErrCAFile", err)
	}
	if err := d.VerifyCA(ctx, settings.Address, settings.Serial, mqtt, filepath.Join(t.TempDir(), "none.pem")); !errors.Is(err, driver.ErrCAFile) {
		t.Errorf("a missing CA file: %v", err)
	}
	heardNothing(t, p)
}
