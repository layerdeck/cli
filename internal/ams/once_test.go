package ams

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
)

// slotStates is each slot's state in a sent body.
func slotStates(t *testing.T, body map[string]any) map[int]string {
	t.Helper()
	out := map[int]string{}
	trays, _ := body["trays"].([]any)
	for _, tr := range trays {
		m := tr.(map[string]any)
		out[int(m["slot"].(float64))] = m["state"].(string)
	}
	return out
}

func TestASyncSendsWhatEverySlotHolds(t *testing.T) {
	w := newWorld(t)
	code, out, errOut := w.run("")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	sent := w.api.sent()
	if len(sent) != 1 {
		t.Fatalf("%d bodies sent", len(sent))
	}
	body := sent[0]
	want := map[int]string{0: "loaded", 1: "loaded", 2: "empty", 3: "unidentified", 16: "loaded", 254: "loaded"}
	if got := slotStates(t, body); !reflect.DeepEqual(got, want) {
		t.Errorf("slots %v, want %v", got, want)
	}
	if body["complete"] != true || !reflect.DeepEqual(body["bridge"], map[string]any{"instance": "abcdef012345", "host": "test-host"}) {
		t.Errorf("body %v", body)
	}
	if _, err := time.Parse("2006-01-02T15:04:05Z", body["observed_at"].(string)); err != nil {
		t.Errorf("observed_at %v", body["observed_at"])
	}
	w.noSecret(out, errOut)
}

func TestADryRunPrintsTheBodyAndSendsNothing(t *testing.T) {
	w := newWorld(t)
	code, out, errOut := w.run("", "--dry-run")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("stdout is not the body: %v\n%s", err, out)
	}
	if len(slotStates(t, body)) != 6 || len(w.api.sent()) != 0 {
		t.Errorf("printed %v, sent %d", body, len(w.api.sent()))
	}
}

// A saved full report is synced as the printer said it when the file was
// written; a capture is replayed first, so a spool loaded during it is a
// reload.
func TestAFileIsSyncedAsOfWhenItWasWritten(t *testing.T) {
	w := newWorld(t)
	dir := t.TempDir()
	report := filepath.Join(dir, "report.json")
	if err := os.WriteFile(report, pushall(t), 0o600); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC)
	if err := os.Chtimes(report, when, when); err != nil {
		t.Fatal(err)
	}
	var full map[string]any
	_ = json.Unmarshal(pushall(t), &full)
	load := map[string]any{"print": map[string]any{"ams": map[string]any{"tray_exist_bits": "f", "ams": []any{map[string]any{"id": "0",
		"tray": []any{map[string]any{"id": "2", "tray_type": "PLA", "tray_color": "FF0000FF", "tray_info_idx": "GFA00"}}}}}}}
	capture := filepath.Join(dir, "capture.json")
	data, _ := json.Marshal(map[string]any{"format": "layerdeck-ams-capture", "version": 1, "pushall": full,
		"deltas": []any{map[string]any{"t": 4.5, "message": load}}})
	if err := os.WriteFile(capture, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ctl := controltest.Start(t)
	for _, file := range []string{report, capture} {
		if code, _, errOut := w.run(control.Path(), "--serial", w.printer.Serial, "--from-file", file); code != 0 {
			t.Fatalf("%s: exit %d: %s", file, code, errOut)
		}
	}
	sent := w.api.sent()
	if len(sent) != 2 || sent[0]["observed_at"] != "2026-12-01T08:30:00Z" {
		t.Fatalf("sent %v", sent)
	}
	reloaded := map[int]bool{}
	for _, tr := range sent[1]["trays"].([]any) {
		m := tr.(map[string]any)
		reloaded[int(m["slot"].(float64))] = m["reloaded"].(bool)
	}
	if !reloaded[2] || reloaded[0] || slotStates(t, sent[1])[2] != "loaded" {
		t.Errorf("capture body %v", sent[1])
	}
	if len(ctl.Steps()) != 0 {
		t.Errorf("a file paused the daemon: %q", ctl.Steps())
	}
}

func TestAFileThatIsNotAFullReportIsRefused(t *testing.T) {
	w := newWorld(t)
	file := filepath.Join(t.TempDir(), "r.json")
	_ = os.WriteFile(file, []byte(`{"print":{"gcode_state":"IDLE"}}`), 0o600)
	code, _, errOut := w.run("", "--serial", w.printer.Serial, "--from-file", file)
	if code != 1 || !strings.Contains(errOut, w.printer.Serial+": "+file+" is not a full pushall report") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

// The usage errors of Python's ams, and the options it had that the daemon
// does now.
func TestUsageErrorsExitTwoAndSayWhy(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--from-file", "x.json"}, "--from-file needs --serial: a saved report belongs to one printer"},
		{[]string{"--serial", "SN9", "--printer-id", "nope"}, "--printer-id must be the printer's uuid from Layerdeck"},
		{[]string{"--serial", "SN9"}, "printer SN9 is not set up: its id on Layerdeck and its address are missing from " + config.Path() +
			". Add it with: /opt/ld/layerdeck ams --serial SN9 --printer-id UUID --printer-ip IP"},
		{[]string{"--watch"}, "--watch is gone: the daemon follows every printer of the account. Run it with /opt/ld/layerdeck run"},
		{[]string{"--all"}, "--all is gone"},
		{[]string{"--server=https://x"}, "--server is gone: linking saves the server. Link with /opt/ld/layerdeck link"},
		{[]string{"--no-preview"}, `--no-preview is gone: put "ams_preview": false in ` + config.Path()},
		{[]string{"--bogus"}, "flag provided but not defined: -bogus"},
		{[]string{"extra"}, `unknown argument "extra"`},
	} {
		code, _, errOut := w.run("", c.args...)
		if code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%q: exit %d, stderr %q", c.args, code, errOut)
		}
	}
	if len(w.api.sent()) != 0 {
		t.Error("a usage error sent something")
	}
}

func TestHelpIsThePlainUsage(t *testing.T) {
	w := newWorld(t)
	code, out, _ := w.run("", "--help")
	if code != 0 || !strings.HasPrefix(out, "usage: layerdeck ams") {
		t.Errorf("exit %d: %q", code, out)
	}
}

// --printer-ip, --printer-id and --ams-model go into the entry, a new one
// for a new serial; what is not given is left as it was.
func TestTheEntryOptionsAreSaved(t *testing.T) {
	w := newWorld(t)
	id := "{0B0C8A4E6F434A399D276B1D2A0C9F22}"
	if code, _, errOut := w.run("", "--serial", "NEW1", "--printer-id", id, "--printer-ip", "127.0.0.1", "--dry-run"); code != 1 {
		// It is set up now, but the fake printer is another serial: the
		// connection fails, and the entry stays saved.
		t.Logf("exit %d: %s", code, errOut)
	}
	if code, _, errOut := w.run("", "--serial", w.printer.Serial, "--ams-model", "AMS Lite", "--dry-run"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	got := w.config().Printers
	if len(got) != 2 {
		t.Fatalf("printers %+v", got)
	}
	if got[0].AMSModel != "AMS Lite" || got[0].PrinterID != printerID || got[0].CertSHA256 == "" {
		t.Errorf("the fake's entry %+v", got[0])
	}
	if got[1].Serial != "NEW1" || got[1].PrinterID != "0b0c8a4e-6f43-4a39-9d27-6b1d2a0c9f22" || got[1].IP != "127.0.0.1" {
		t.Errorf("the new entry %+v", got[1])
	}
}

// The daemon steps aside while the printer is used, and follows it again
// after.
func TestTheDaemonIsPausedWhileThePrinterIsUsed(t *testing.T) {
	w := newWorld(t)
	ctl := controltest.Start(t)
	if code, _, errOut := w.run(control.Path(), "--dry-run"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	serial := w.printer.Serial
	if got, want := ctl.Steps(), []string{"pause " + serial + " 300", "resume " + serial}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
}

// A daemon whose watcher did not stop in time is said; its lease is still
// ended when the command is done.
func TestAPauseThatDidNotTakeHoldIsSaidAndStillEnded(t *testing.T) {
	w := newWorld(t)
	ctl := controltest.Start(t)
	ctl.SetPauseError(errors.New("the watcher of printer X did not stop within 5s"))
	code, _, errOut := w.run(control.Path(), "--dry-run")
	if code != 0 || !strings.Contains(errOut, "the running daemon did not step aside") ||
		!strings.Contains(errOut, "did not stop within 5s") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	serial := w.printer.Serial
	if got, want := ctl.Steps(), []string{"pause " + serial + " 300", "resume " + serial}; !reflect.DeepEqual(got, want) {
		t.Errorf("steps %q, want %q", got, want)
	}
}

func TestWhatTheServerDidWithEachSlotIsSaid(t *testing.T) {
	w := newWorld(t)
	w.api.answerSlots(
		map[string]any{"slot_index": 0, "status": "auto_assigned"},
		map[string]any{"slot_index": 3, "status": "needs_confirmation"},
	)
	code, _, errOut := w.run("", "-v")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{
		"slot 0: auto_assigned",
		"slot 1: matched automatically. Undo on the printer page if it is wrong",
		"slot 4: pick its spool on the printer page or run /opt/ld/layerdeck ams --serial " + w.printer.Serial + " --ask",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut)
		}
	}
}

func TestARefusalOfTheServerIsSaidWithItsFix(t *testing.T) {
	w := newWorld(t)
	serial := w.printer.Serial
	for _, c := range []struct {
		status int
		header http.Header
		answer string
		want   string
	}{
		{http.StatusTooManyRequests, http.Header{"Retry-After": {"42"}}, "", serial + ": the server asked to wait 42 s. Try again then"},
		{http.StatusGone, nil, "", serial + ": printer " + serial + " was archived on the website"},
		{http.StatusBadRequest, nil, `{"error":{"message":"trays: too many\u001b[31m"}}`, serial + ": the server answered 400: trays: too many[31m"},
	} {
		w.api.fail(c.status, c.header, c.answer)
		code, _, errOut := w.run("")
		if code != 1 || !strings.Contains(errOut, c.want) {
			t.Errorf("%d: exit %d, stderr %q", c.status, code, errOut)
		}
	}
	cfg := w.config()
	cfg.Token = "other"
	w.save(cfg)
	w.api.fail(0, nil, "")
	code, _, errOut := w.run("")
	if code != 1 || !strings.Contains(errOut, "the server rejected this computer's token (revoked?). Relink with: /opt/ld/layerdeck link") {
		t.Errorf("401: exit %d, stderr %q", code, errOut)
	}
}

// $LAYERDECK_ACCESS_CODE is one printer's: it counts only with --serial.
func TestTheAccessCodeFromTheEnvironmentNeedsSerial(t *testing.T) {
	w := newWorld(t)
	cfg := w.config()
	cfg.Printers[0].AccessCode = ""
	w.save(cfg)
	w.env["LAYERDECK_ACCESS_CODE"] = w.printer.AccessCode
	code, out, errOut := w.run("", "--dry-run")
	if code != 1 || !strings.Contains(errOut, "no LAN access code for printer "+w.printer.Serial) {
		t.Errorf("without --serial: exit %d, stderr %q", code, errOut)
	}
	w.noSecret(out, errOut)
	if code, _, errOut := w.run("", "--serial", w.printer.Serial, "--dry-run"); code != 0 {
		t.Errorf("with --serial: exit %d, stderr %q", code, errOut)
	}
}

func TestAnInterruptExitsWith130(t *testing.T) {
	w := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	code := Main(ctx, []string{"--dry-run"}, Env{Stdout: &strings.Builder{}, Stderr: &strings.Builder{}, Driver: w.driver})
	if code != 130 {
		t.Errorf("exit %d", code)
	}
}

// The commands the daemon's watcher and the preview reader tell a person
// to run are options this command takes.
func TestTheFixesOthersNameAreOptions(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	for _, args := range [][]string{
		{"--serial", "SN1", "--trust-new-cert", fp},
		{"--serial", "SN1", "--repin"},
		{"--serial", "SN1", "--preview-test", "preview.png"},
		{"--serial", "SN1", "--ask"},
	} {
		if _, err := parse(args); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}
