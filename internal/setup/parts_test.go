package setup

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/driver"
)

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Slicers are found where each OS keeps their settings, and a preset that
// runs layerdeck is counted, in JSON (one line or several) and INI.
func TestFindSlicersReadsPresetsAndWritesNothing(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{}
	getenv := func(k string) string { return env[k] }
	write(t, filepath.Join(home, ".config/BambuStudio/user/123/process/a.json"),
		"{\n  \"post_process\": [\n    \"/home/me/bin/layerdeck\"\n  ],\n  \"name\": \"a\"\n}\n")
	write(t, filepath.Join(home, ".config/BambuStudio/user/123/process/b.json"), `{"post_process": [], "name": "layerdeck notes"}`)
	write(t, filepath.Join(home, ".var/app/io.github.softfever.OrcaSlicer/config/OrcaSlicer/user/default/process/c.json"),
		`{"post_process": ["\"C:\\Users\\Jane Doe\\layerdeck\\layerdeck.exe\""]}`)
	write(t, filepath.Join(home, ".config/PrusaSlicer/print/d.ini"), "post_process = /opt/layerdeck/layerdeck\nlayer_height = 0.2\n")
	before := snapshot(t, home)
	got := FindSlicers("linux", home, getenv)
	if len(got) != 3 {
		t.Fatalf("found %+v", got)
	}
	want := map[string]int{"Bambu Studio": 1, "OrcaSlicer": 1, "PrusaSlicer": 1}
	for _, s := range got {
		if s.Hooked != want[s.Name] || s.Menu == "" {
			t.Errorf("%s: %+v", s.Name, s)
		}
	}
	if after := snapshot(t, home); after != before {
		t.Errorf("FindSlicers changed files")
	}
	if got := FindSlicers("darwin", home, getenv); len(got) != 0 {
		t.Errorf("darwin found %+v", got)
	}
	write(t, filepath.Join(home, "Library/Application Support/OrcaSlicer/x"), "")
	if got := FindSlicers("darwin", home, getenv); len(got) != 1 || got[0].Name != "OrcaSlicer" {
		t.Errorf("darwin found %+v", got)
	}
	env["APPDATA"] = filepath.Join(home, "Roaming")
	write(t, filepath.Join(home, "Roaming/PrusaSlicer/print/e.ini"), "post_process = \n")
	if got := FindSlicers("windows", home, getenv); len(got) != 1 || got[0].Name != "PrusaSlicer" || got[0].Hooked != 0 {
		t.Errorf("windows found %+v", got)
	}
}

func snapshot(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			raw, _ := os.ReadFile(path)
			b.WriteString(path + "=" + string(raw) + ";" + fi.ModTime().String() + "\n")
		}
		return nil
	})
	return b.String()
}

// The QR code is square, has its quiet zone, and draws the same with or
// without colour.
func TestQRDrawsTheCodeInHalfBlocks(t *testing.T) {
	lines := QR("https://www.layerdeck.net/link?code=ABCD-1234", false)
	if len(lines) == 0 {
		t.Fatal("no code")
	}
	n := ansi.StringWidth(lines[0])
	if len(lines) != (n+1)/2 {
		t.Errorf("%d lines for %d columns", len(lines), n)
	}
	if lines[0] != strings.Repeat("█", n) {
		t.Errorf("no quiet zone on top: %q", lines[0])
	}
	if n > 37 {
		t.Errorf("%d columns: wider than a phone's terminal", n)
	}
	colour := QR("https://www.layerdeck.net/link?code=ABCD-1234", true)
	if len(colour) != len(lines) || ansi.StringWidth(colour[3]) != n {
		t.Errorf("colour %d lines, %d wide", len(colour), ansi.StringWidth(colour[3]))
	}
	if QR(strings.Repeat("x", 4000), false) != nil {
		t.Error("an overlong text was encoded")
	}
}

// Trust follows ams: a pin must match; the FTPS certificate shares the
// MQTT pin when it is the same certificate.
func TestTrusts(t *testing.T) {
	p := Printer{Inspection: &Inspection{MQTTCert: certA, FTPSCert: certA}}
	if m, f := p.Trusts(); m != TrustNew || f != TrustNew {
		t.Errorf("new: %v %v", m, f)
	}
	trustAll(&p, false)
	if m, f := p.Trusts(); m != Trusted || f != Trusted || p.NewFTPSPin != "" {
		t.Errorf("trusted: %v %v %q", m, f, p.NewFTPSPin)
	}
	p = Printer{entry: &config.Printer{CertSHA256: certB}, Inspection: &Inspection{MQTTCert: certA, FTPSCert: certB}}
	if m, f := p.Trusts(); m != TrustChanged || f != Trusted {
		t.Errorf("changed: %v %v", m, f)
	}
	trustAll(&p, false)
	if p.NewPin != "" {
		t.Error("a changed pin was trusted without repin")
	}
	trustAll(&p, true)
	if p.NewPin != certA {
		t.Error("repin")
	}
	p = Printer{entry: &config.Printer{CertSHA256: certA}, Inspection: &Inspection{MQTTCert: certA, FTPSCert: certB}}
	if m, f := p.Trusts(); m != Trusted || f != TrustNew {
		t.Errorf("ftps new: %v %v", m, f)
	}
	trustAll(&p, false)
	if p.NewFTPSPin != certB || p.NewPin != "" {
		t.Errorf("ftps pin %q %q", p.NewPin, p.NewFTPSPin)
	}
	p = Printer{entry: &config.Printer{CAFile: "/etc/bambu-ca.pem"}, Inspection: &Inspection{MQTTCert: certA}}
	if m, f := p.Trusts(); m != Trusted || f != TrustUnknown {
		t.Errorf("ca file: %v %v", m, f)
	}
	p.Inspection.FTPSCert, p.Inspection.FTPSCAErr = certB, errors.New("not signed")
	if m, f := p.Trusts(); m != Trusted || f != TrustRefused || len(p.Asks(true)) != 0 {
		t.Errorf("ca file refused: %v %v %v", m, f, p.Asks(true))
	}
}

// trustAll says yes to every certificate question.
func trustAll(p *Printer, repin bool) {
	for _, a := range p.Asks(repin) {
		p.Trust(a)
	}
}

// Match keeps the config's address and an entry's watcher choice, and
// never chooses a printer it cannot reach or drive.
func TestMatch(t *testing.T) {
	off := false
	cfg := config.Config{Printers: []config.Printer{{Serial: serial2, IP: "10.0.0.2", Enabled: &off}}}
	rows := Match(cfg, []Remote{{ID: "p1", Serial: serial}, {ID: "p2", Serial: serial2}, {ID: "p4", Serial: " ", Family: "bambu"}},
		[]driver.Found{{Serial: strings.ToLower(serial), Address: "10.0.0.1"}})
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	if !rows[0].Chosen || rows[0].Address != "10.0.0.1" || !rows[0].Heard {
		t.Errorf("heard: %+v", rows[0])
	}
	if rows[1].Chosen || rows[1].Address != "10.0.0.2" {
		t.Errorf("watcher off: %+v", rows[1])
	}
	if rows[2].Supported || rows[2].Chosen {
		t.Errorf("no serial: %+v", rows[2])
	}
}

// The account's printers are read by account.Fetch's rules, within the
// wizard's timeout, and their text made safe for a terminal: an item that
// is not an object is skipped, not the whole list.
func TestFetchPrintersFollowsTheAccountRules(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != account.Path || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `[42, {"id":"p1","name":"Bench\u001b]52;c;ZXZpbA==\u0007","serial":"01P00A000000001","model":"P1S\u001b]0;x\u0007","family":"bambu","local_ip":"192.168.1.50"},
			{"id":"p2","name":"Old","serial":""}, {"id":"p3","serial":"01P00A000000003","local_ip":"1.2.3.4; rm -rf"}, {"name":"no id"}]`)
	}))
	t.Cleanup(srv.Close)
	got, err := FetchPrinters(context.Background(), api.NewClient("layerdeck/test", netx.Dial()), srv.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	if got[0].Name != "Bench]52;c;ZXZpbA==" || got[0].Model != "P1S]0;x" || got[0].LocalIP != "192.168.1.50" {
		t.Errorf("first %+v", got[0])
	}
	if got[2].LocalIP != "" {
		t.Errorf("an address that is not one was kept: %q", got[2].LocalIP)
	}
}

// A printer the account lists without a serial takes the serial of the
// config's entry with its printer_id, as account.Merge does; config
// entries match by their exact serial, as Merge's do.
func TestMatchTakesTheSerialFromTheConfigsPrinterID(t *testing.T) {
	cfg := config.Config{Printers: []config.Printer{{Serial: serial, PrinterID: "p1", IP: "10.0.0.9", AccessCode: accessCode}}}
	rows := Match(cfg, []Remote{{ID: "p1", Name: "Bench", Family: "bambu"}}, nil)
	if len(rows) != 1 || rows[0].Serial != serial || !rows[0].Supported || rows[0].Address != "10.0.0.9" || !rows[0].HasCode() {
		t.Errorf("rows %+v", rows)
	}
	rows = Match(cfg, []Remote{{ID: "p9", Serial: strings.ToLower(serial)}}, nil)
	if len(rows) != 1 || rows[0].entry != nil {
		t.Errorf("an entry matched another case: %+v", rows)
	}
}
