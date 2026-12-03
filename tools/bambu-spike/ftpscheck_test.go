package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/layerdeck/bambu-mqtt/bambutest"
)

// plate3MF is a .gcode.3mf as Bambu Studio sends one: a ZIP holding the
// plate's G-code and its image, large enough that reading its central
// directory needs ranged reads that stop early.
func plate3MF(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string][]byte{
		"Metadata/plate_1.gcode": bytes.Repeat([]byte("G1 X1 Y1\n"), 4096),
		"Metadata/plate_1.png":   append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 8192)...),
	} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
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
