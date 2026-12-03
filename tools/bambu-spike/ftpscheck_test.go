package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/bambu-mqtt/ftps"
)

// plate3MF is a .gcode.3mf as Bambu Studio sends one: a ZIP holding the
// plate's G-code and its image, plus a few hundred small members, so the
// central directory is over 4 KiB. archive/zip reads it in 4 KiB steps, and
// the first step stops before the end of the file: that read ends the FTPS
// connection and the next one dials again.
func plate3MF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	members := []struct {
		name string
		body []byte
	}{
		{"Metadata/plate_1.gcode", bytes.Repeat([]byte("G1 X1 Y1\n"), 4096)},
		{"Metadata/plate_1.png", append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 8192)...)},
	}
	for i := range 300 {
		members = append(members, struct {
			name string
			body []byte
		}{fmt.Sprintf("Metadata/slice_info_%03d.config", i), []byte("x")})
	}
	for _, m := range members {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: m.name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// countingDialer counts the connections made to one port.
type countingDialer struct {
	netDialer
	port  string
	mu    sync.Mutex
	count int
}

func (d *countingDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if _, port, _ := net.SplitHostPort(address); port == d.port {
		d.mu.Lock()
		d.count++
		d.mu.Unlock()
	}
	return d.netDialer.DialContext(ctx, network, address)
}

func (d *countingDialer) dials() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.count
}

func TestPlateCheckDialsAgainAfterAReadThatStopsEarly(t *testing.T) {
	p := bambutest.New(t)
	archive := plate3MF(t)
	if len(archive) < 40000 {
		t.Fatalf("test archive is %d bytes", len(archive))
	}
	p.PutFile("/cache/job.gcode.3mf", archive)
	d := &countingDialer{port: p.FTPSPort}
	tg := fakeTarget(p)
	tg.Dialer = d
	rec := &recorder{}
	s := &session{dial: func() (*ftps.Client, error) {
		return ftps.Dial(t.Context(), tg.Host, tg.AccessCode, ftps.Options{
			Port: tg.FTPSPort, Timeout: tg.Timeout, Dialer: tg.Dialer,
			TLSConfig: rec.config("ftps", "", false),
		})
	}}
	defer s.drop()

	c := plateCheck(t.Context(), s, []entry{{Path: "/cache/job.gcode.3mf", Size: int64(len(archive))}})
	if !strings.Contains(c.Detail, "1 .3mf files read: 1 hold") {
		t.Errorf("ftps.plate = %q", c.Detail)
	}
	if n := d.dials(); n < 2 {
		t.Errorf("%d control connections: a read that stops early should have ended one and dialled again", n)
	}
}

func TestFTPSChecksPassWithAFileAndRest(t *testing.T) {
	p := bambutest.New(t)
	p.PutFile("/cache/job.gcode.3mf", plate3MF(t))
	p.PutFile("/cache/notes.txt", []byte("hello world"))

	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	for _, id := range []string{"ftps.tls", "ftps.login", "ftps.resume", "ftps.retr", "ftps.range_end", "ftps.range_early"} {
		wantStatus(t, got, id, pass)
		if !got[id].Gate {
			t.Errorf("%s should be a gate check", id)
		}
	}
	for _, id := range []string{"ftps.list", "ftps.nlst", "ftps.missing", "ftps.rest", "ftps.size", "ftps.plate"} {
		wantStatus(t, got, id, info)
	}
	if d := got["ftps.plate"].Detail; !strings.Contains(d, "1 .3mf files read: 1 hold") {
		t.Errorf("ftps.plate = %q", d)
	}
	if d := got["ftps.missing"].Detail; !strings.Contains(d, "refused with 550") {
		t.Errorf("ftps.missing = %q", d)
	}
	if d := got["ftps.list"].Detail; strings.Contains(d, "notes") || strings.Contains(d, "job") {
		t.Errorf("ftps.list names a file; it must give counts only: %q", d)
	}
}

func TestNoFileSkipsTheFileChecksAndSaysHowToGetOne(t *testing.T) {
	p := bambutest.New(t)
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	wantStatus(t, got, "ftps.resume", pass)
	for _, id := range []string{"ftps.retr", "ftps.range_end", "ftps.range_early"} {
		wantStatus(t, got, id, skip)
		if !got[id].Gate || !strings.Contains(got[id].Detail, "Send") {
			t.Errorf("%s = %+v", id, got[id])
		}
	}
}

func TestARefusedRestTurnsTheRangeChecksIntoNonGateSkips(t *testing.T) {
	p := bambutest.New(t)
	p.Refuse("REST")
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	wantStatus(t, got, "ftps.retr", pass)
	for _, id := range []string{"ftps.range_end", "ftps.range_early"} {
		wantStatus(t, got, id, skip)
		if got[id].Gate {
			t.Errorf("%s should not hold the gate when the printer takes no REST", id)
		}
	}
}

func TestAFailedRestIsNotARefusal(t *testing.T) {
	p := bambutest.New(t)
	p.Answer("REST", "450 busy")
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	for _, id := range []string{"ftps.range_end", "ftps.range_early"} {
		if !got[id].Gate || got[id].Status == skip {
			t.Errorf("%s = %+v: a 4xx to REST must leave the range checks as gate checks that ran", id, got[id])
		}
	}
	wantStatus(t, got, "ftps.range_end", fail)
	wantStatus(t, got, "ftps.range_early", fail)
	if strings.Contains(got["ftps.rest"].Detail, "REST is refused") {
		t.Errorf("ftps.rest = %q", got["ftps.rest"].Detail)
	}
}

func TestARefusedRestSaysSoInTheRestCheck(t *testing.T) {
	p := bambutest.New(t)
	p.Refuse("REST")
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	if d := got["ftps.rest"].Detail; !strings.Contains(d, "REST is refused") {
		t.Errorf("ftps.rest = %q", d)
	}
}

func TestRefusedSizeAndNlstAreInfoNotFailures(t *testing.T) {
	p := bambutest.New(t)
	p.Refuse("SIZE", "NLST")
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))
	wantStatus(t, got, "ftps.size", info)
	wantStatus(t, got, "ftps.nlst", info)
	wantStatus(t, got, "ftps.retr", pass)
	if !strings.Contains(got["ftps.size"].Detail, "refused") {
		t.Errorf("ftps.size = %q", got["ftps.size"].Detail)
	}
}

func TestAWrongAccessCodeFailsTheFTPSLogin(t *testing.T) {
	p := bambutest.New(t)
	tg := fakeTarget(p)
	tg.AccessCode = "00000000"
	got := byID(runFTPS(t.Context(), tg, &recorder{}))
	wantStatus(t, got, "ftps.tls", pass)
	wantStatus(t, got, "ftps.login", fail)
}

func TestParseListKeepsSpacesInNames(t *testing.T) {
	got := parseList("/cache", []string{
		"-rw-r--r--    1 0        0              12 Jan 01 00:00 my file.3mf",
		"drwxr-xr-x    2 0        0               0 Jan 01 00:00 sub",
		"total 8",
	})
	want := []entry{{Path: "/cache/my file.3mf", Size: 12}, {Path: "/cache/sub", Dir: true}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("parseList = %+v, want %+v", got, want)
	}
}

func TestAFailingTransferNeverNamesTheFile(t *testing.T) {
	p := bambutest.New(t)
	p.PutFile("/cache/secret-job.3mf", []byte("hello world"))
	for _, verb := range []string{"SIZE", "RETR", "REST"} {
		p.Answer(verb, "450 busy")
	}
	for _, c := range runFTPS(t.Context(), fakeTarget(p), &recorder{}) {
		if strings.Contains(c.Detail, "secret-job") {
			t.Errorf("%s names the file: %q", c.ID, c.Detail)
		}
	}
}

func TestScrubDropsThePathAndAnEchoedName(t *testing.T) {
	err := errors.New("ftps RETR /cache/secret-job.3mf: 450 secret-job.3mf is busy")
	if got := scrub(err, "/cache/secret-job.3mf"); strings.Contains(got, "secret-job") {
		t.Errorf("scrub = %q", got)
	}
}

func TestParseListSkipsLinks(t *testing.T) {
	got := parseList("/cache", []string{
		"lrwxrwxrwx    1 0        0               9 Jan 01 00:00 latest.3mf -> job.3mf",
		"-rw-r--r--    1 0        0              12 Jan 01 00:00 job.3mf",
	})
	if len(got) != 1 || got[0].Path != "/cache/job.3mf" {
		t.Fatalf("parseList = %+v", got)
	}
	if _, ok := chooseFile("", got); !ok {
		t.Fatal("the file should be chosen")
	}
	if f, _ := chooseFile("", parseList("/", []string{"lrwxrwxrwx 1 0 0 9 Jan 01 00:00 a -> b"})); f.Path != "" {
		t.Errorf("a symlink was chosen: %+v", f)
	}
}

// A printer that refuses LIST for every folder (the fake answers per verb,
// not per path) never made a data connection, so session resumption was not
// tested: the gate check is skipped with the reason, not failed, and the
// listing says what each folder answered.
func TestARefusedListSkipsResumeAndNamesEachFolder(t *testing.T) {
	p := bambutest.New(t)
	p.Answer("LIST", "550 Permission denied.")
	p.Refuse("NLST")
	got := byID(runFTPS(t.Context(), fakeTarget(p), &recorder{}))

	wantStatus(t, got, "ftps.resume", skip)
	if !got["ftps.resume"].Gate || !strings.Contains(got["ftps.resume"].Detail, "refused every LIST") {
		t.Errorf("ftps.resume = %+v", got["ftps.resume"])
	}
	wantStatus(t, got, "ftps.list", info)
	for _, dir := range storageDirs {
		if want := dir + ": refused (550)"; !strings.Contains(got["ftps.list"].Detail, want) {
			t.Errorf("ftps.list = %q, want %q in it", got["ftps.list"].Detail, want)
		}
	}
}

// A printer whose data connection does not resume still fails the check.
func TestAFileDownloadStillProvesResumptionWhenListIsRefused(t *testing.T) {
	p := bambutest.New(t)
	p.PutFile("/data/job.3mf", []byte("hello world"))
	p.Answer("LIST", "550 Permission denied.")
	tg := fakeTarget(p)
	tg.File = "/data/job.3mf"
	got := byID(runFTPS(t.Context(), tg, &recorder{}))
	wantStatus(t, got, "ftps.resume", pass)
}

// --file names a .3mf the listings do not show (the fake lists no folders,
// so a file below /cache/sub is invisible to them): it is still read for a
// plate image.
func TestAFile3MFGivenWithFileIsCheckedForAPlateImage(t *testing.T) {
	p := bambutest.New(t)
	p.PutFile("/cache/sub/Job.GCODE.3MF", plate3MF(t))
	tg := fakeTarget(p)
	tg.File = "/cache/sub/Job.GCODE.3MF"
	got := byID(runFTPS(t.Context(), tg, &recorder{}))
	wantStatus(t, got, "ftps.retr", pass)
	if d := got["ftps.plate"].Detail; !strings.Contains(d, "1 .3mf files read: 1 hold") {
		t.Errorf("ftps.plate = %q", d)
	}
}
