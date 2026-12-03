package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Bambu printers announce themselves with SSDP NOTIFY on UDP 2021, which is
// how Bambu Studio finds them (layerdeck_ams.py 1.6.12: DISCOVERY_PORT,
// SETUP_LISTEN, parse_announcement, Discovery).
const (
	discoveryPort   = "2021"
	discoveryListen = 8 * time.Second // SETUP_LISTEN
	maxListen       = 60
	announcementMax = 4096
	printerNT       = "urn:bambulab-com:device:3dprinter"
	shownMax        = 64 // the longest name or model shown on the terminal
)

var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`) // SERIAL_SHAPE

// found is one printer's announcement. Name is what its owner called it and
// stays on the terminal: it never goes into a report.
type found struct {
	Serial, Address, Model, Name string
}

// parseAnnouncement reads a Bambu printer's announcement. The address must
// be a private one: anything on the network can send this, and it only says
// where to try. Only a --pin makes the certificate decide whether to trust
// it; without one, anything on the network could have sent it.
func parseAnnouncement(data []byte) (found, bool) {
	text := strings.ToValidUTF8(string(data[:min(len(data), announcementMax)]), "�")
	headers := map[string]string{}
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	for _, line := range lines[1:] {
		if key, value, ok := strings.Cut(line, ":"); ok {
			headers[strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
		}
	}
	if !strings.HasPrefix(strings.ToLower(headers["nt"]), printerNT) {
		return found{}, false
	}
	serial := headers["usn"]
	addr, err := netip.ParseAddr(headers["location"])
	if err != nil || !serialShape.MatchString(serial) {
		return found{}, false
	}
	// A zone is any bytes after %, and the address goes to the terminal.
	if addr.Zone() != "" || (!addr.IsPrivate() && !addr.IsLinkLocalUnicast()) || addr.IsLoopback() || addr.IsMulticast() {
		return found{}, false
	}
	return found{
		Serial: serial, Address: addr.String(),
		Model: printable(headers["devmodel.bambu.com"]), Name: printable(headers["devname.bambu.com"]),
	}, true
}

// printable drops the control characters a terminal would act on, and
// shortens what is left: the model and the name come from the network.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > shownMax {
		s = string(r[:shownMax])
	}
	return s
}

// listener hears announcements on one UDP port.
type listener struct{ pc net.PacketConn }

// openListener binds the port with address reuse, as Python does, so it can
// share it with Bambu Studio where the OS allows.
func openListener(ctx context.Context, port string) (*listener, error) {
	lc := net.ListenConfig{Control: reuseAddress}
	pc, err := lc.ListenPacket(ctx, "udp4", net.JoinHostPort("", port))
	if err != nil {
		return nil, fmt.Errorf("could not listen for printer announcements on UDP %s "+
			"(Bambu Studio on this computer may hold it; close it and try again): %w", port, err)
	}
	return &listener{pc: pc}, nil
}

func (l *listener) Port() string {
	_, port, _ := net.SplitHostPort(l.pc.LocalAddr().String())
	return port
}

func (l *listener) Close() error { return l.pc.Close() }

// collect gathers announcements for d, one per serial, and returns early:
// the first announcement of want (if not empty, compared without regard to
// case) ends the wait.
func (l *listener) collect(ctx context.Context, d time.Duration, want string) map[string]found {
	seen := map[string]found{}
	deadline := time.Now().Add(d)
	buf := make([]byte, announcementMax)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		_ = l.pc.SetReadDeadline(minTime(deadline, time.Now().Add(250*time.Millisecond)))
		n, _, err := l.pc.ReadFrom(buf)
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			continue
		}
		if err != nil {
			break
		}
		if f, ok := parseAnnouncement(buf[:n]); ok {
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

// locate finds serial's address. With no host it must hear the printer;
// with one it only reports what it heard, and the typed address is used.
func locate(ctx context.Context, l *listener, host, serial string, d time.Duration) (string, check, error) {
	c := check{ID: "net.discovery", Status: info}
	seen := l.collect(ctx, d, serial)
	var f found
	heard := false
	for _, s := range seen {
		if strings.EqualFold(s.Serial, serial) {
			f, heard = s, true
		}
	}
	others := len(seen)
	if heard {
		others--
	}
	switch {
	case heard && host == "":
		c.Detail = "the printer announced itself on UDP 2021, and its announced address was used"
		return f.Address, c, nil
	case heard && host != f.Address:
		c.Detail = "the printer announced a different address than --host; --host was used"
		return host, c, nil
	case heard:
		c.Detail = "the printer announced itself at the --host address"
		return host, c, nil
	case host == "":
		return "", c, fmt.Errorf("printer %s did not announce itself within %s (%d other printers did); "+
			"pass --host with its address (on the printer's screen: Settings, Network)", serial, d, others)
	}
	c.Detail = fmt.Sprintf("the printer did not announce itself within %s (%d other printers did); --host was used", d, others)
	return host, c, nil
}

// openAnnouncements binds the announcement port. Tests replace it: none of
// them may bind UDP 2021.
var openAnnouncements = func(ctx context.Context) (*listener, error) {
	return openListener(ctx, discoveryPort)
}

// findPrinter settles t.Host before anything connects, unless --no-discover.
// It returns the net.discovery check to record (nil when none) and false when
// the command must stop; it has then said why on stderr.
func findPrinter(ctx context.Context, o *options, t *target, prog string, stderr io.Writer) (*check, bool) {
	if o.noDiscover {
		return nil, true
	}
	l, err := openAnnouncements(ctx)
	if err != nil {
		if t.Host == "" {
			fmt.Fprintf(stderr, "%s: %v\n", prog, err)
			return nil, false
		}
		return &check{ID: "net.discovery", Status: info, Detail: "not listening for announcements: " + err.Error() + "; --host was used"}, true
	}
	typed := t.Host
	host, c, err := locate(ctx, l, typed, t.Serial, time.Duration(o.discoverSeconds)*time.Second)
	_ = l.Close()
	switch {
	case ctx.Err() != nil:
		fmt.Fprintf(stderr, "%s: interrupted\n", prog)
		return nil, false
	case err != nil:
		fmt.Fprintf(stderr, "%s: %v\n", prog, err)
		return nil, false
	}
	t.Host = host
	if typed == "" {
		fmt.Fprintf(stderr, "found %s at %s\n", t.Serial, host)
		if t.Pin == "" {
			fmt.Fprintf(stderr, "warning: %s comes from an unauthenticated announcement and no --pin was given; "+
				"anything on this network could have sent it. Pass --pin (the cert_sha256 from the Python config) "+
				"or --host to be sure.\n", host)
		}
	}
	return &c, true
}

// runDiscover lists the printers heard on this network. The output goes to
// the terminal only: it holds the printers' names and is never written to a
// file.
func runDiscover(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bambu-spike discover", flag.ContinueOnError)
	fs.SetOutput(stderr)
	seconds := fs.Int("seconds", int(discoveryListen/time.Second), "how long to listen, 1 to 60")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *seconds < 1 || *seconds > maxListen {
		fmt.Fprintln(stderr, "bambu-spike discover: --seconds is 1 to 60, and nothing else may follow")
		return 2
	}
	l, err := openAnnouncements(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike discover: %v\n", err)
		return 1
	}
	defer func() { _ = l.Close() }()
	fmt.Fprintf(stderr, "listening for printer announcements for %d s…\n", *seconds)
	seen := l.collect(ctx, time.Duration(*seconds)*time.Second, "")
	if len(seen) == 0 {
		fmt.Fprintln(stderr, "bambu-spike discover: no printer announced itself. "+
			"Is it on this network and switched on? Its screen shows its address (Settings, Network); pass that as --host.")
		return 1
	}
	list := make([]found, 0, len(seen))
	for _, f := range seen {
		list = append(list, f)
	}
	slices.SortFunc(list, func(a, b found) int { return strings.Compare(a.Serial, b.Serial) })
	for _, f := range list {
		fmt.Fprintln(stdout, strings.TrimRight(fmt.Sprintf("%s  %s  %s  %s", f.Serial, f.Address, f.Model, f.Name), " "))
	}
	return 0
}
