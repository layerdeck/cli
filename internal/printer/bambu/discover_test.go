package bambu

import (
	"bytes"
	"net"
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
