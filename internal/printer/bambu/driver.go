// Package bambu is the Bambu Lab printer driver: announcements on UDP 2021,
// MQTT over TLS on 8883 with the access code and a pinned certificate, and
// the printer's reports merged as Python 1.6.13's bridge merges them.
package bambu

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/layerdeck/bambu-mqtt/probe"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/driver"
)

const (
	// connectTimeout bounds the handshake and the first full report.
	connectTimeout = 20 * time.Second
	// resnapshot is how long a session lasts: a change report never says
	// that a unit was unplugged, a fresh full report does. Once an hour is
	// far under the every-five-minutes limit a P1P is said to tolerate.
	resnapshot = time.Hour
	// versionGrace is how long a full report waits for get_version's
	// answer, which names the AMS models.
	versionGrace = 3 * time.Second
)

// Driver is the Bambu Lab driver. The zero value uses the printer's real
// ports and netx's dialer; tests set the fields.
type Driver struct {
	// MQTTPort, DiscoveryPort and FTPSPort override 8883, 2021 and 990.
	MQTTPort, DiscoveryPort, FTPSPort string
	// Dial overrides netx.Dial().
	Dial netx.DialFunc
	// Now overrides time.Now.
	Now func() time.Time
	// ConnectTimeout, Resnapshot and VersionGrace override the defaults.
	ConnectTimeout, Resnapshot, VersionGrace time.Duration

	// accept overrides fromItself (tests: their datagrams come from
	// loopback).
	accept func(src net.Addr, f driver.Found) bool
}

var _ driver.Driver = (*Driver)(nil)

// CheckCertificate is the check of the printer's certificate: against the
// pin, or against the CA file that replaces it. The other IDs are probe's.
const CheckCertificate = "certificate"

// Family is "bambu".
func (d *Driver) Family() string { return "bambu" }

// Checks probes a printer without a session: whether it answers on 8883,
// whether it presents the trusted certificate, and whether it takes the
// access code.
func (d *Driver) Checks(ctx context.Context, p driver.Printer) []driver.Check {
	if p.Address == "" {
		return []driver.Check{{ID: probe.CheckPrinter, Level: driver.LevelFail, Detail: driver.ErrNoAddress.Error()}}
	}
	t := &trust{}
	tlsCfg, err := t.config(p, p.CertSHA256)
	if err != nil {
		return []driver.Check{{ID: CheckCertificate, Level: driver.LevelFail, Detail: err.Error()}}
	}
	opts := probe.Options{Dialer: d.dialer(), TLSConfig: tlsCfg, MQTTPort: d.MQTTPort, ConnectTimeout: d.connectTimeout()}
	reach := probe.Reachable(ctx, p.Address, opts)
	if !reach.OK {
		return []driver.Check{{ID: reach.Name, Level: driver.LevelFail, Detail: reach.Detail}}
	}
	out := []driver.Check{{ID: reach.Name, Level: driver.LevelOK, Detail: reach.Detail}}
	if p.AccessCode == "" {
		return append(out, driver.Check{ID: probe.CheckAccess, Level: driver.LevelFail, Detail: driver.ErrNoAccessCode.Error()})
	}
	access := probe.Access(ctx, p.Address, p.AccessCode, opts)
	switch refused := t.refused(); {
	case refused != nil:
		level := driver.LevelFail
		if errors.Is(refused, driver.ErrNotTrusted) {
			level = driver.LevelWarn
		}
		out = append(out, driver.Check{ID: CheckCertificate, Level: level, Detail: refused.Error()})
	case access.OK:
		out = append(out, driver.Check{ID: access.Name, Level: driver.LevelOK, Detail: access.Detail})
	default:
		out = append(out, driver.Check{ID: access.Name, Level: driver.LevelFail, Detail: access.Detail})
	}
	return out
}

func (d *Driver) dialer() dialer {
	if d.Dial != nil {
		return dialer(d.Dial)
	}
	return dialer(netx.Dial())
}

func (d *Driver) now() func() time.Time {
	if d.Now != nil {
		return d.Now
	}
	return time.Now
}

func (d *Driver) connectTimeout() time.Duration { return orDefault(d.ConnectTimeout, connectTimeout) }
func (d *Driver) resnapshot() time.Duration     { return orDefault(d.Resnapshot, resnapshot) }
func (d *Driver) versionGrace() time.Duration   { return orDefault(d.VersionGrace, versionGrace) }

func orDefault(v, d time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return d
}

// dialer adapts a netx.DialFunc to bambu-mqtt's ContextDialer, so every
// connection goes through netx (tests allow only loopback).
type dialer netx.DialFunc

func (f dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return f(ctx, network, address)
}
