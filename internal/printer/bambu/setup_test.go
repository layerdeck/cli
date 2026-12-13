package bambu

import (
	"context"
	"encoding/hex"
	"net"
	"testing"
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
