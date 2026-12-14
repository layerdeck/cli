package bambu

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/termsafe"
)

// Bambu printers announce themselves with SSDP NOTIFY on UDP 2021, which is
// how Bambu Studio finds them (Python 1.6.13's Discovery; ported from
// tools/bambu-spike, which tried it on a P2S).
const (
	discoveryPort   = "2021"
	announcementMax = 4096
	printerNT       = "urn:bambulab-com:device:3dprinter"
)

// serialShape is a serial the bridge accepts (Python's SERIAL_SHAPE).
var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// Discover listens for announcements for up to wait and returns the
// printers heard, by serial. A port it cannot bind is an error: Bambu Studio
// on this computer may hold it.
func (d *Driver) Discover(ctx context.Context, wait time.Duration) ([]driver.Found, error) {
	l, err := d.openListener(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Close() }()
	return l.discover(ctx, wait), nil
}

var _ driver.Listener = (*Driver)(nil)

// Listen hears announcements until ctx ends, and calls heard for each.
// A port it cannot bind is an error: Bambu Studio on this computer may
// hold it.
func (d *Driver) Listen(ctx context.Context, heard func(driver.Found)) error {
	return d.listen(ctx, heard, nil)
}

// listen is Listen; bound, when set, is told the port once it is bound.
func (d *Driver) listen(ctx context.Context, heard func(driver.Found), bound func(port string)) error {
	l, err := d.openListener(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = l.Close() }()
	logx.Infof("listening for printer announcements on UDP %s", l.Port())
	if bound != nil {
		bound(l.Port())
	}
	stop := context.AfterFunc(ctx, func() { _ = l.Close() })
	defer stop()
	buf := make([]byte, announcementMax)
	for {
		n, src, err := l.pc.ReadFrom(buf)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return fmt.Errorf("stopped listening for printer announcements on UDP %s: %w", l.Port(), err)
		}
		if f, ok := l.parse(buf[:n], src); ok {
			heard(f)
		}
	}
}

func (d *Driver) announcePort() string {
	if d.DiscoveryPort != "" {
		return d.DiscoveryPort
	}
	return discoveryPort
}

// discover is every printer heard for wait, by serial.
func (l *listener) discover(ctx context.Context, wait time.Duration) []driver.Found {
	seen := l.collect(ctx, wait, "")
	out := make([]driver.Found, 0, len(seen))
	for _, f := range seen {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Serial < out[j].Serial })
	return out
}

// parseAnnouncement reads a Bambu printer's announcement. The address must
// be a private one: anything on the network can send this, and it only says
// where to try; the pinned certificate decides.
func parseAnnouncement(data []byte) (driver.Found, bool) {
	text := strings.ToValidUTF8(string(data[:min(len(data), announcementMax)]), "�")
	headers := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, line := range lines[1:] {
		if key, value, ok := strings.Cut(line, ":"); ok {
			headers[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
		}
	}
	if !strings.HasPrefix(strings.ToLower(headers["nt"]), printerNT) {
		return driver.Found{}, false
	}
	serial := headers["usn"]
	addr, err := netip.ParseAddr(headers["location"])
	if err != nil || !serialShape.MatchString(serial) {
		return driver.Found{}, false
	}
	// A zone is any bytes after %, and the address goes to the terminal.
	if addr.Zone() != "" || (!addr.IsPrivate() && !addr.IsLinkLocalUnicast()) || addr.IsLoopback() || addr.IsMulticast() {
		return driver.Found{}, false
	}
	return driver.Found{
		Serial: serial, Address: addr.String(),
		Model: termsafe.Text(headers["devmodel.bambu.com"]), Name: termsafe.Text(headers["devname.bambu.com"]),
		Connection: connections[strings.ToLower(headers["devconnect.bambu.com"])],
		Bound:      bindings[strings.ToLower(headers["devbind.bambu.com"])],
		Firmware:   termsafe.Text(headers["devversion.bambu.com"]),
	}, true
}

// The network settings a printer announces. These header names and values
// are the ones Bambu Studio's SSDP discovery reads (DevConnect, DevBind,
// DevVersion), and a P2S on firmware 01.03.00.00 sent them on 2026-12-13
// ("DevConnect.bambu.com: lan", "DevBind.bambu.com: free"). Any other
// value is "" (not said): text from the network never passes through these
// two fields.
var (
	connections = map[string]string{"lan": "lan", "cloud": "cloud"}
	bindings    = map[string]string{"occupied": "yes", "free": "no"}
)

// listener hears announcements on one UDP port. accept says whether an
// announcement counts, given where its datagram came from.
type listener struct {
	pc     net.PacketConn
	accept func(src net.Addr, f driver.Found) bool
}

// openListener binds the port with address reuse, as Python does, so it can
// share it with Bambu Studio where the OS allows.
func openListener(ctx context.Context, port string) (*listener, error) {
	lc := net.ListenConfig{Control: reuseAddress}
	pc, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort("", port))
	if err != nil {
		return nil, fmt.Errorf("could not listen for printer announcements on UDP %s "+
			"(Bambu Studio on this computer may hold it. Close it and try again): %w", port, err)
	}
	return &listener{pc: pc, accept: fromItself}, nil
}

// openListener is the driver's port, with its accept.
func (d *Driver) openListener(ctx context.Context) (*listener, error) {
	l, err := openListener(ctx, d.announcePort())
	if err == nil && d.accept != nil {
		l.accept = d.accept
	}
	return l, err
}

// parse is the announcement in data, sent from src, when it counts.
func (l *listener) parse(data []byte, src net.Addr) (driver.Found, bool) {
	f, ok := parseAnnouncement(data)
	if !ok || !l.accept(src, f) {
		return driver.Found{}, false
	}
	return f, true
}

// fromItself is true when the datagram came from the address the
// announcement names. Any host can send any announcement; this keeps one
// from naming another host's address.
func fromItself(src net.Addr, f driver.Found) bool {
	udp, ok := src.(*net.UDPAddr)
	if !ok || udp == nil {
		return false
	}
	from, ok := netip.AddrFromSlice(udp.IP)
	named, err := netip.ParseAddr(f.Address)
	return ok && err == nil && from.Unmap() == named.Unmap()
}

func (l *listener) Port() string {
	_, port, _ := net.SplitHostPort(l.pc.LocalAddr().String())
	return port
}

func (l *listener) Close() error { return l.pc.Close() }

// collect gathers announcements for d, one per serial, and returns early:
// the first announcement of want (if not empty, compared without regard to
// case) ends the wait.
func (l *listener) collect(ctx context.Context, d time.Duration, want string) map[string]driver.Found {
	seen := map[string]driver.Found{}
	deadline := time.Now().Add(d)
	buf := make([]byte, announcementMax)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		_ = l.pc.SetReadDeadline(minTime(deadline, time.Now().Add(250*time.Millisecond)))
		n, src, err := l.pc.ReadFrom(buf)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			continue
		}
		if err != nil {
			break
		}
		if f, ok := l.parse(buf[:n], src); ok {
			seen[f.Serial] = f
			if want != "" && strings.EqualFold(f.Serial, want) {
				break
			}
		}
	}
	return seen
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
