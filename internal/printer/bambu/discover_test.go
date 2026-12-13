package bambu

import (
	"bytes"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// announcement is a Bambu printer's SSDP NOTIFY, as Python's
// test_layerdeck_all.py builds it.
func announcement(serial, ip, nt string) []byte {
	if nt == "" {
		nt = "urn:bambulab-com:device:3dprinter:1"
	}
	return []byte("NOTIFY * HTTP/1.1\r\nHOST: 239.255.255.250:1990\r\nServer: UPnP/1.0\r\n" +
		"Location: " + ip + "\r\nNT: " + nt + "\r\nUSN: " + serial + "\r\nDevModel.bambu.com: C12\r\n" +
		"DevName.bambu.com: Bench\r\n\r\n")
}

func TestAnAnnouncementGivesItsSerialAddressAndModel(t *testing.T) {
	f, ok := parseAnnouncement(announcement("01P00A391800123", "192.168.1.50", ""))
	if !ok || f != (driver.Found{Serial: "01P00A391800123", Address: "192.168.1.50", Model: "C12", Name: "Bench"}) {
		t.Fatalf("parseAnnouncement = %+v, %v", f, ok)
	}
}

// withHeaders adds header lines to an announcement.
func withHeaders(data []byte, lines ...string) []byte {
	extra := ""
	for _, l := range lines {
		extra += l + "\r\n"
	}
	return bytes.Replace(data, []byte("\r\n\r\n"), []byte("\r\n"+extra+"\r\n"), 1)
}

// The headers Bambu Studio's discovery reads say LAN-only or cloud mode,
// whether the printer is bound to an account, and the firmware. A value
// that is not one of the known ones is not said: network text never
// passes through Connection or Bound.
func TestAnAnnouncementGivesTheNetworkSettings(t *testing.T) {
	for _, c := range []struct {
		lines                       []string
		connection, bound, firmware string
	}{
		{[]string{"DevConnect.bambu.com: lan", "DevBind.bambu.com: free", "DevVersion.bambu.com: 01.02.03.04"}, "lan", "no", "01.02.03.04"},
		{[]string{"DevConnect.bambu.com: cloud", "DevBind.bambu.com: occupied"}, "cloud", "yes", ""},
		{[]string{"devconnect.bambu.com:  LAN ", "DEVBIND.BAMBU.COM: Occupied"}, "lan", "yes", ""},
		{[]string{"DevConnect.bambu.com: \x1b[2Jlan", "DevBind.bambu.com: maybe; rm -rf ~"}, "", "", ""},
		{[]string{"DevConnect.bambu.com:", "DevBind.bambu.com: "}, "", "", ""},
		{nil, "", "", ""},
		{[]string{"DevVersion.bambu.com: 01.\x1b[2J09\u202e"}, "", "", "01.[2J09"},
	} {
		f, ok := parseAnnouncement(withHeaders(announcement("SN1", "192.168.1.50", ""), c.lines...))
		if !ok || f.Connection != c.connection || f.Bound != c.bound || f.Firmware != c.firmware {
			t.Errorf("%q: parseAnnouncement = %+v, %v", c.lines, f, ok)
		}
	}
}

// A P2S's announcement as it arrived on 2026-12-13 (firmware 01.03.00.00),
// with its serial and address replaced.
func TestARealP2SAnnouncementSaysLANOnlyAndNotBound(t *testing.T) {
	data := []byte("NOTIFY * HTTP/1.1\r\nHost: 239.255.255.250:1990\r\nServer: UPnP/1.0\r\n" +
		"Location: 192.168.1.50\r\nNT: urn:bambulab-com:device:3dprinter:1\r\nNTS: ssdp:alive\r\n" +
		"USN: 22E8AJ5C2700000\r\nCache-Control: max-age=1800\r\nDevModel.bambu.com: N7\r\n" +
		"DevName.bambu.com: P2S Combo\r\nDevConnect.bambu.com: lan\r\nDevBind.bambu.com: free\r\n" +
		"Devseclink.bambu.com: secure\r\nDevInf.bambu.com: wlan0\r\nDevVersion.bambu.com: 01.03.00.00\r\n" +
		"DevCap.bambu.com: 1\r\n\r\n")
	want := driver.Found{Serial: "22E8AJ5C2700000", Address: "192.168.1.50", Model: "N7", Name: "P2S Combo",
		Connection: "lan", Bound: "no", Firmware: "01.03.00.00"}
	if f, ok := parseAnnouncement(data); !ok || f != want {
		t.Fatalf("parseAnnouncement = %+v, %v", f, ok)
	}
}

// Anything on the network can send this, and it only says where to try.
func TestAnythingElseIsIgnored(t *testing.T) {
	for _, data := range [][]byte{
		announcement("01P00A391800123", "192.168.1.50", "urn:schemas-upnp-org:device:basic:1"),
		announcement("01P00A391800123", "8.8.8.8", ""),
		announcement("01P00A391800123", "127.0.0.1", ""),
		announcement("SN; rm -rf ~", "192.168.1.50", ""),
		announcement("01P00A391800123", "printer.local", ""),
		announcement("01P00A391800123", "fe80::1%eth0", ""),
		[]byte("\xff\xfe not text"),
	} {
		if f, ok := parseAnnouncement(data); ok {
			t.Errorf("parseAnnouncement(%q) = %+v, want nothing", data[:min(40, len(data))], f)
		}
	}
}

// Nor format characters: a right-to-left override (U+202E) or a zero-width
// space would make a shown name read as another.
func TestAnAnnouncedNameCannotCarryTerminalControls(t *testing.T) {
	data := bytes.Replace(announcement("SN1", "192.168.1.50", ""), []byte("Bench"), []byte("\x1b[2Jevil\x07\u202egnp.exe\u200b"), 1)
	data = bytes.Replace(data, []byte("C12"), []byte("C\u200e1\ufeff2"), 1)
	if f, ok := parseAnnouncement(data); !ok || f.Name != "[2Jevilgnp.exe" || f.Model != "C12" {
		t.Fatalf("parseAnnouncement = %+v, %v", f, ok)
	}
}

func TestDiscoverListsWhatItHeardBySerial(t *testing.T) {
	l, err := openListener(t.Context(), "0")
	if err != nil {
		t.Skipf("cannot bind a UDP port here: %v", err)
	}
	defer func() { _ = l.Close() }()
	l.accept = func(net.Addr, driver.Found) bool { return true } // the test sends from loopback
	for _, a := range [][]byte{
		announcement("SN2", "192.168.1.78", ""), []byte("noise"), announcement("SN1", "192.168.1.77", ""),
	} {
		conn, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", l.Port()))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = conn.Write(a)
		_ = conn.Close()
	}
	got := l.discover(t.Context(), 300*time.Millisecond)
	if len(got) != 2 || got[0].Serial != "SN1" || got[1].Address != "192.168.1.78" {
		t.Fatalf("discover = %+v", got)
	}
}

// Listen hears every announcement until its context ends. The test binds
// port 0, never 2021.
func TestListenHearsAnnouncementsUntilItsContextEnds(t *testing.T) {
	// The test sends from loopback; the datagrams count as sent from
	// 192.168.1.77, so only an announcement of that address is heard.
	d := &Driver{DiscoveryPort: "0", accept: func(_ net.Addr, f driver.Found) bool {
		return fromItself(&net.UDPAddr{IP: net.IPv4(192, 168, 1, 77), Port: 2021}, f)
	}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ports := make(chan string, 1)
	heard := make(chan driver.Found, 4)
	done := make(chan error, 1)
	go func() {
		done <- d.listen(ctx, func(f driver.Found) { heard <- f }, func(port string) { ports <- port })
	}()
	var port string
	select {
	case port = <-ports:
	case err := <-done:
		t.Skipf("cannot bind a UDP port here: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not bind")
	}
	conn, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	for _, a := range [][]byte{[]byte("noise"), announcement("SN2", "192.168.1.78", ""), announcement("SN1", "192.168.1.77", "")} {
		if _, err := conn.Write(a); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case f := <-heard:
		if f.Serial != "SN1" || f.Address != "192.168.1.77" {
			t.Fatalf("heard %+v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Listen heard nothing")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Listen = %v after its context ended", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Listen did not return after its context ended")
	}
}

func TestListenFailsOnAPortItCannotBind(t *testing.T) {
	// A port that is not a number cannot be bound.
	err := (&Driver{DiscoveryPort: "not-a-port"}).Listen(t.Context(), func(driver.Found) {})
	if err == nil || !strings.Contains(err.Error(), "Bambu Studio") {
		t.Fatalf("Listen = %v", err)
	}
}

var _ driver.Listener = (*Driver)(nil)

// Anything on the network can send an announcement, but not from another
// address than its own: one whose Location is not where it came from is
// ignored.
func TestAnAnnouncementCountsOnlyFromTheAddressItNames(t *testing.T) {
	f := driver.Found{Serial: "SN1", Address: "192.168.1.77"}
	for _, c := range []struct {
		src  net.Addr
		want bool
	}{
		{&net.UDPAddr{IP: net.IPv4(192, 168, 1, 77), Port: 2021}, true},
		{&net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.77"), Port: 2021}, true},
		{&net.UDPAddr{IP: net.IPv4(192, 168, 1, 78), Port: 2021}, false},
		{&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2021}, false},
		{&net.TCPAddr{IP: net.IPv4(192, 168, 1, 77), Port: 2021}, false},
		{nil, false},
	} {
		if got := fromItself(c.src, f); got != c.want {
			t.Errorf("fromItself(%v) = %v", c.src, got)
		}
	}
}
