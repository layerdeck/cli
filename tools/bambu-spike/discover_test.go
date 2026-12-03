package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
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
	if !ok || f != (found{Serial: "01P00A391800123", Address: "192.168.1.50", Model: "C12", Name: "Bench"}) {
		t.Fatalf("parseAnnouncement = %+v, %v", f, ok)
	}
}

// The same cases as Python's test_anything_else_is_ignored: anything on the
// network can send this, and it only says where to try.
func TestAnythingElseIsIgnored(t *testing.T) {
	for _, data := range [][]byte{
		announcement("01P00A391800123", "192.168.1.50", "urn:schemas-upnp-org:device:basic:1"),
		announcement("01P00A391800123", "8.8.8.8", ""),
		announcement("01P00A391800123", "127.0.0.1", ""),
		announcement("SN; rm -rf ~", "192.168.1.50", ""),
		announcement("01P00A391800123", "printer.local", ""),
		announcement("01P00A391800123", "fe80::1%\x1b[2J\x07", ""),
		announcement("01P00A391800123", "fe80::1%eth0", ""),
		[]byte("\xff\xfe not text"),
	} {
		if f, ok := parseAnnouncement(data); ok {
			t.Errorf("parseAnnouncement(%q) = %+v, want nothing", data[:min(40, len(data))], f)
		}
	}
}

// The name and model go to the terminal, and anything on the network can
// send them: control characters (an escape sequence) must not get there.
func TestAnAnnouncedNameCannotCarryTerminalControls(t *testing.T) {
	data := bytes.Replace(announcement("SN1", "192.168.1.50", ""), []byte("Bench"), []byte("\x1b[2Jevil\x07"), 1)
	f, ok := parseAnnouncement(data)
	if !ok || f.Name != "[2Jevil" {
		t.Fatalf("parseAnnouncement = %+v, %v", f, ok)
	}
}

func send(t *testing.T, port string, data []byte) {
	t.Helper()
	conn, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write(data); err != nil {
		t.Fatal(err)
	}
}

func openTestListener(t *testing.T) *listener {
	t.Helper()
	l, err := openListener(t.Context(), "0")
	if err != nil {
		t.Skipf("cannot bind a UDP port here: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestTheListenerHearsAnnouncementsAndStopsAtTheWantedOne(t *testing.T) {
	l := openTestListener(t)
	send(t, l.Port(), []byte("noise"))
	send(t, l.Port(), announcement("SN2", "192.168.1.78", ""))
	send(t, l.Port(), announcement("SN1", "192.168.1.77", ""))
	start := time.Now()
	got := l.collect(t.Context(), 5*time.Second, "SN1")
	if got["SN1"].Address != "192.168.1.77" || got["SN2"].Address != "192.168.1.78" {
		t.Fatalf("collect = %+v", got)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("collect should return as soon as the wanted serial is heard")
	}
}

func TestLocateUsesTheAnnouncedAddressWhenNoHostIsGiven(t *testing.T) {
	l := openTestListener(t)
	send(t, l.Port(), announcement("SN1", "192.168.1.77", ""))
	host, c, err := locate(t.Context(), l, "", "SN1", 5*time.Second)
	if err != nil || host != "192.168.1.77" || c.ID != "net.discovery" || c.Gate || c.Status != info {
		t.Fatalf("locate = %q, %+v, %v", host, c, err)
	}
}

func TestLocateKeepsTheTypedHostAndSaysWhenTheAnnouncementDiffers(t *testing.T) {
	l := openTestListener(t)
	send(t, l.Port(), announcement("SN1", "192.168.1.77", ""))
	host, c, err := locate(t.Context(), l, "192.168.1.50", "SN1", 5*time.Second)
	if err != nil || host != "192.168.1.50" || !strings.Contains(c.Detail, "different address") {
		t.Fatalf("locate = %q, %+v, %v", host, c, err)
	}
}

func TestLocateWithoutAHostFailsWhenThePrinterIsSilent(t *testing.T) {
	l := openTestListener(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, _, err := locate(ctx, l, "", "SN1", 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "--host") {
		t.Fatalf("locate = %v, want an error that says to pass --host", err)
	}
}

func TestLocateWithAHostOnlyNotesASilentPrinter(t *testing.T) {
	l := openTestListener(t)
	host, c, err := locate(t.Context(), l, "192.168.1.50", "SN1", 300*time.Millisecond)
	if err != nil || host != "192.168.1.50" || c.Status != info || !strings.Contains(c.Detail, "did not announce") {
		t.Fatalf("locate = %q, %+v, %v", host, c, err)
	}
}

// useAnnouncements makes the commands listen on a test port instead of UDP
// 2021, and returns that port. No test binds 2021.
func useAnnouncements(t *testing.T) string {
	t.Helper()
	l := openTestListener(t)
	prev := openAnnouncements
	openAnnouncements = func(context.Context) (*listener, error) { return l, nil }
	t.Cleanup(func() { openAnnouncements = prev })
	return l.Port()
}

func noAnnouncements(t *testing.T) {
	t.Helper()
	prev := openAnnouncements
	openAnnouncements = func(context.Context) (*listener, error) { return nil, errors.New("port taken") }
	t.Cleanup(func() { openAnnouncements = prev })
}

func TestDiscoverListsThePrintersSortedBySerial(t *testing.T) {
	port := useAnnouncements(t)
	send(t, port, announcement("SN2", "192.168.1.78", ""))
	send(t, port, announcement("SN1", "192.168.1.77", ""))
	var stdout, stderr bytes.Buffer
	if code := run([]string{"discover", "--seconds", "1"}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}
	want := "SN1  192.168.1.77  C12  Bench\nSN2  192.168.1.78  C12  Bench\n"
	if stdout.String() != want {
		t.Errorf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestDiscoverExitsOneWhenNothingIsHeardOrTheListenerFails(t *testing.T) {
	useAnnouncements(t)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"discover", "--seconds", "1"}, &stdout, &stderr); code != 1 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), "Settings") {
		t.Errorf("silent network: exit %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
	}
	noAnnouncements(t)
	stderr.Reset()
	if code := run([]string{"discover", "--seconds", "1"}, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "port taken") {
		t.Errorf("failed listener: exit %d, stderr %q", code, stderr.String())
	}
}

func TestWithoutAHostASilentPrinterStopsTheRunBeforeAnyConnection(t *testing.T) {
	useAnnouncements(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", "12345678")
	out := filepath.Join(t.TempDir(), "r.json")
	var stderr bytes.Buffer
	// An address is never dialled: testenv fails the run on a non-loopback dial.
	args := []string{"--serial", "SN1", "--discover-seconds", "1", "--out", out}
	if code := run(args, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "--host") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a report was written")
	}
	useAnnouncements(t) // the first run closed its listener: give the capture its own
	args = []string{"capture", "--serial", "SN1", "--discover-seconds", "1", "--out", out}
	stderr.Reset()
	if code := run(args, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "did not announce") {
		t.Fatalf("capture: exit %d, stderr %q", code, stderr.String())
	}
}

func TestWithoutAHostAFailedListenerStopsTheRun(t *testing.T) {
	noAnnouncements(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", "12345678")
	var stderr bytes.Buffer
	if code := run([]string{"--serial", "SN1", "--out", filepath.Join(t.TempDir(), "r.json")}, io.Discard, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "port taken") {
		t.Fatalf("exit %d, stderr %q", code, stderr.String())
	}
}

// With a host, discovery is a note in the report and the run goes on, with
// the discovery line first. The printer's name never reaches the report.
func TestTheReportStartsWithTheDiscoveryCheckAndNeverHoldsTheName(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	port := useAnnouncements(t)
	send(t, port, announcement(p.Serial, "192.168.1.77", ""))
	out := filepath.Join(t.TempDir(), "report.json")
	args := append(withoutNoDiscover(spikeArgs(p, out)), "--discover-seconds", "2")
	var stdout bytes.Buffer
	run(args, &stdout, io.Discard)
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stdout.String(), "INFO  net.discovery") {
		t.Errorf("the summary does not start with the discovery check:\n%s", stdout.String())
	}
	for _, s := range []string{"Bench", "192.168.1.77", p.Host} {
		if bytes.Contains(body, []byte(s)) {
			t.Errorf("%q is in the report", s)
		}
	}
	if !bytes.Contains(body, []byte("different address")) {
		t.Errorf("the report does not say the announcement differed:\n%s", body)
	}
}

func TestWithAHostAFailedListenerIsANoteAndTheRunGoesOn(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	noAnnouncements(t)
	out := filepath.Join(t.TempDir(), "report.json")
	args := spikeArgs(p, out)
	args = withoutNoDiscover(args)
	var stdout bytes.Buffer
	if code := run(args, &stdout, io.Discard); code != 0 {
		t.Fatalf("exit %d\n%s", code, stdout.String())
	}
	if !strings.HasPrefix(stdout.String(), "INFO  net.discovery") || !strings.Contains(stdout.String(), "port taken") {
		t.Errorf("the summary does not note the failed listener:\n%s", stdout.String())
	}
}

func withoutNoDiscover(args []string) []string {
	var out []string
	for _, a := range args {
		if a != "--no-discover" {
			out = append(out, a)
		}
	}
	return out
}

func TestLocateFindsAPrinterWhateverTheCaseOfItsSerial(t *testing.T) {
	l := openTestListener(t)
	send(t, l.Port(), announcement("01P00A391800123", "192.168.1.77", ""))
	start := time.Now()
	host, _, err := locate(t.Context(), l, "", "01p00a391800123", 5*time.Second)
	if err != nil || host != "192.168.1.77" || time.Since(start) > 3*time.Second {
		t.Fatalf("locate = %q, %v after %s", host, err, time.Since(start))
	}
}

// An address that came from an announcement is not authenticated: without a
// --pin or a --host the person is told before the access code is sent.
func TestAnUnauthenticatedAddressIsWarnedAboutUnlessPinnedOrTyped(t *testing.T) {
	pin := strings.Repeat("ab", 32)
	for _, c := range []struct {
		name, host, pin string
		warns           bool
	}{
		{"discovered, no pin", "", "", true},
		{"discovered, pinned", "", pin, false},
		{"typed host", "192.168.1.50", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			port := useAnnouncements(t)
			send(t, port, announcement("SN1", "192.168.1.77", ""))
			tg := target{Host: c.host, Serial: "SN1", Pin: c.pin}
			var stderr bytes.Buffer
			chk, ok := findPrinter(t.Context(), &options{discoverSeconds: 2}, &tg, "bambu-spike", &stderr)
			if !ok || chk == nil {
				t.Fatalf("findPrinter = %v, %v; stderr %q", chk, ok, stderr.String())
			}
			warned := strings.Contains(stderr.String(), "unauthenticated announcement")
			if warned != c.warns {
				t.Errorf("warned = %v, want %v; stderr %q", warned, c.warns, stderr.String())
			}
			if c.warns && !strings.Contains(stderr.String(), "warning: 192.168.1.77 comes from") {
				t.Errorf("the warning does not name the address: %q", stderr.String())
			}
		})
	}
}
