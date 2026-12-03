package main

import (
	"context"
	"net"
	"strings"
	"time"

	bambu "github.com/layerdeck/bambu-mqtt"

	"github.com/layerdeck/cli/internal/netx"
)

// target is one printer and how to reach it.
type target struct {
	Host, Serial, AccessCode string
	// Pin is the MQTT certificate's SHA-256 in hex to require; empty
	// reports whatever the printer presents.
	Pin string
	// MQTTPort and FTPSPort override the printer's ports: a forwarded
	// printer, or the fake in tests.
	MQTTPort, FTPSPort string
	// File is the FTPS file to download; empty picks the smallest one.
	File string
	// Clients is how many extra MQTT connections to try at once; 0 skips.
	Clients int
	// Timeout bounds each connection, each wait for an answer and each whole
	// download: bambu-mqtt sets one deadline per transfer.
	Timeout time.Duration
	// LegacyCiphers also offers the TLS suites Go leaves out by default.
	LegacyCiphers bool
	Dialer        bambu.ContextDialer
}

type status string

const (
	pass status = "pass"
	fail status = "fail"
	skip status = "skip"
	info status = "info"
)

// check is one line of the report. A gate check must pass for the driver to
// be built (the plan's Decision 1); an info check only informs it.
type check struct {
	ID     string `json:"id"`
	Gate   bool   `json:"gate"`
	Status status `json:"status"`
	Detail string `json:"detail"`
}

// netDialer hands bambu-mqtt the client's own dialer, which tests restrict
// to loopback (internal/testenv).
type netDialer struct{}

func (netDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return netx.Dial()(ctx, network, address)
}

// publisher is the part of an MQTT client that sends a request.
type publisher interface {
	Publish(ctx context.Context, payload []byte) error
}

// publishWithin sends payload and gives up after d: Publish waits for the
// broker with no deadline of its own.
func publishWithin(ctx context.Context, p publisher, payload []byte, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return p.Publish(ctx, payload)
}

func errText(err error, fallback string) string {
	if err != nil {
		return err.Error()
	}
	return fallback
}

func orDefault(port, def string) string {
	if port == "" {
		return def
	}
	return port
}

func joinOrNone(items []string) string {
	if len(items) == 0 {
		return "none"
	}
	return strings.Join(items, ", ")
}
