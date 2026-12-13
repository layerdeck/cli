package ams

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/printer/bambu"
)

// reportAfterVersion sends payload once the client has asked for
// get_version, which it does after pushall: the payload comes after the
// full report.
func (w *world) reportAfterVersion(payload []byte) {
	go func() {
		for raw := range w.printer.Requests() {
			if strings.Contains(string(raw), "get_version") {
				w.printer.Report(payload)
				return
			}
		}
	}()
}

func TestACaptureIsRecordedRedactedAndPrivate(t *testing.T) {
	w := newWorld(t)
	// The fixture has get_version's answer folded in, so it would be kept
	// as the version reply, as Python keeps it: the printer sends them
	// apart.
	var full map[string]any
	_ = json.Unmarshal(pushall(t), &full)
	delete(full, "info")
	snapshot, _ := json.Marshal(full)
	w.printer.SetSnapshot(snapshot)
	ctl := controltest.Start(t)
	serial, code := w.printer.Serial, w.printer.AccessCode
	w.reportAfterVersion([]byte(`{"print":{"command":"push_status","msg":1,"note":"device/` + serial + `/report code ` + code + ` at 127.0.0.1"}}`))
	out := filepath.Join(t.TempDir(), "sub", "p2s.json")
	rc, stdout, errOut := w.run(control.Path(), "--serial", serial, "--capture", out, "--capture-seconds", "1")
	if rc != 0 {
		t.Fatalf("exit %d: %s", rc, errOut)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(out); runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", info.Mode().Perm())
	}
	for _, secret := range []string{serial, code, "127.0.0.1", "A1B2C3D4E5F60718293A4B5C6D7E8F90"} {
		if strings.Contains(string(data), secret) {
			t.Errorf("%q is in the capture", secret)
		}
	}
	var doc struct {
		Format   string            `json:"format"`
		Seconds  float64           `json:"seconds"`
		Pushall  map[string]any    `json:"pushall"`
		Deltas   []json.RawMessage `json:"deltas"`
		Redacted []string          `json:"redacted"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Format != bambu.CaptureFormat || doc.Seconds != 1 || doc.Pushall == nil || len(doc.Deltas) != 1 ||
		!reflect.DeepEqual(doc.Redacted, bambu.Redacted) {
		t.Errorf("capture %s", data)
	}
	if !strings.Contains(string(doc.Deltas[0]), "device/SERIAL/report code ACCESS-CODE at IP-1") {
		t.Errorf("delta %s", doc.Deltas[0])
	}
	abs, _ := filepath.Abs(out)
	for _, want := range []string{"recording printer " + serial + " for 1 s after its full report…", "wrote " + abs,
		"Please share this file with the Layerdeck maintainers"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q: %s", want, errOut)
		}
	}
	if got := ctl.Steps(); !reflect.DeepEqual(got, []string{"pause " + serial + " 31", "resume " + serial}) {
		t.Errorf("steps %q", got)
	}
	if len(w.api.sent()) != 0 {
		t.Error("a capture sent the trays")
	}
	w.noSecret(stdout, errOut)
}

// Every access code the run knows is redacted, not only the one it used:
// the entry's access_code, its access_code_file's, and
// $LAYERDECK_ACCESS_CODE.
func TestACaptureRedactsEveryKnownAccessCode(t *testing.T) {
	w := newWorld(t)
	serial := w.printer.Serial
	file := filepath.Join(t.TempDir(), "code.txt")
	if err := os.WriteFile(file, []byte("FILECODE-333\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := w.config()
	cfg.Printers[0].AccessCode, cfg.Printers[0].AccessCodeFile = "INLINE-111", file
	w.save(cfg)
	w.env["LAYERDECK_ACCESS_CODE"] = " " + w.printer.AccessCode + " " // the one used
	w.reportAfterVersion([]byte(`{"print":{"command":"push_status","note":"codes INLINE-111 FILECODE-333 ` +
		w.printer.AccessCode + `"}}`))
	out := filepath.Join(t.TempDir(), "p.json")
	if rc, _, errOut := w.run("", "--serial", serial, "--capture", out, "--capture-seconds", "1"); rc != 0 {
		t.Fatalf("exit %d: %s", rc, errOut)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"INLINE-111", "FILECODE-333", w.printer.AccessCode} {
		if strings.Contains(string(data), secret) {
			t.Errorf("%q is in the capture", secret)
		}
	}
	if !strings.Contains(string(data), "codes ACCESS-CODE ACCESS-CODE ACCESS-CODE") {
		t.Errorf("the note is not in the capture, redacted: %s", data)
	}
}

// A printer that sends no full report still gives a file, with what it
// did send, and says so. A capture needs only the printer's address.
func TestACaptureWithoutAFullReportSaysSo(t *testing.T) {
	w := newWorld(t)
	cfg := w.config()
	cfg.Printers[0].PrinterID = ""
	w.save(cfg)
	w.printer.SetSnapshot([]byte(`{"print":{"command":"push_status","gcode_state":"IDLE"}}`))
	w.driver.ConnectTimeout = 300 * time.Millisecond
	out := filepath.Join(t.TempDir(), "c.json")
	rc, _, errOut := w.run("", "--serial", w.printer.Serial, "--capture", out, "--capture-seconds", "1")
	if rc != 0 || !strings.Contains(errOut, "the printer sent no full AMS report; the file holds only what it did send") {
		t.Fatalf("exit %d: %s", rc, errOut)
	}
	var doc map[string]any
	data, _ := os.ReadFile(out)
	if err := json.Unmarshal(data, &doc); err != nil || doc["pushall"] != nil || len(doc["deltas"].([]any)) == 0 {
		t.Errorf("capture %s (%v)", data, err)
	}
}

func TestAnInterruptedCaptureWritesNothing(t *testing.T) {
	w := newWorld(t)
	out := filepath.Join(t.TempDir(), "c.json")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for raw := range w.printer.Requests() {
			if strings.Contains(string(raw), "get_version") {
				cancel()
				return
			}
		}
	}()
	var errOut strings.Builder
	rc := Main(ctx, []string{"--serial", w.printer.Serial, "--capture", out, "--capture-seconds", "30"}, Env{
		Stdin: strings.NewReader(""), Stdout: &strings.Builder{}, Stderr: &errOut, Driver: w.driver,
	})
	if rc != 130 {
		t.Errorf("exit %d: %s", rc, errOut.String())
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a file was written (%v)", err)
	}
}

func TestCaptureUsageErrors(t *testing.T) {
	w := newWorld(t)
	cfg := w.config()
	cfg.Printers = append(cfg.Printers, config.Printer{Serial: "ZZ9", IP: "127.0.0.1", PrinterID: printerID})
	w.save(cfg)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--capture-seconds", "5"}, "--capture-seconds goes with --capture and is 1 to 1800"},
		{[]string{"--capture", "c.json", "--capture-seconds", "0"}, "--capture-seconds goes with --capture and is 1 to 1800"},
		{[]string{"--capture", "c.json", "--capture-seconds", "1801"}, "--capture-seconds goes with --capture and is 1 to 1800"},
		{[]string{"--capture", "c.json", "--capture-seconds", "x"}, "invalid value"},
		{[]string{"--capture", "c.json"}, "--capture records one printer: pass --serial, without --from-file"},
		{[]string{"--capture", "c.json", "--serial", "ZZ9", "--from-file", "r.json"}, "--capture records one printer"},
	} {
		code, _, errOut := w.run("", c.args...)
		if code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%q: exit %d, stderr %q", c.args, code, errOut)
		}
	}
}

func TestReplayLoadsPrintsWhatACaptureHolds(t *testing.T) {
	w := newWorld(t)
	// It reads nothing else: a config that cannot be read is no matter.
	if err := os.WriteFile(config.Path(), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctl := controltest.Start(t)
	code, out, errOut := w.run(control.Path(), "--replay-loads", "../../testdata/ams/replay_load_idle.json")
	if code != 0 || !strings.Contains(errOut, "1 filament load(s) outside a print") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	var want []any
	readJSON(t, "../../testdata/golden/ams/replay_load_idle.json", &want)
	var got any
	if len(lines) != 1 || json.Unmarshal([]byte(lines[0]), &got) != nil || !reflect.DeepEqual(got, want[0]) {
		t.Errorf("stdout %q, want %v", out, want)
	}
	if !strings.HasPrefix(lines[0], `{"ams_unit":`) {
		t.Errorf("the keys are not sorted: %s", lines[0])
	}
	if len(ctl.Steps()) != 0 || len(w.api.sent()) != 0 {
		t.Error("a replay paused the daemon or sent something")
	}

	notCapture := filepath.Join(t.TempDir(), "r.json")
	_ = os.WriteFile(notCapture, pushall(t), 0o600)
	if code, _, errOut := w.run("", "--replay-loads", notCapture); code != 1 || !strings.Contains(errOut, notCapture+" is not a --capture file") {
		t.Errorf("not a capture: exit %d, %s", code, errOut)
	}
	if code, _, errOut := w.run("", "--replay-loads", filepath.Join(t.TempDir(), "none.json")); code != 1 || !strings.Contains(errOut, "none.json") {
		t.Errorf("missing: exit %d, %s", code, errOut)
	}
}

func TestACaptureIsSortedAsPythonSortsIt(t *testing.T) {
	version := []byte(`{"info":{"command":"get_version","module":[]}}`)
	full := pushall(t)
	change := []byte(`{"print":{"msg":1}}`)
	var reports []bambu.TimedReport
	for i, raw := range [][]byte{change, version, full, version, full, change} {
		var msg map[string]any
		_ = json.Unmarshal(raw, &msg)
		reports = append(reports, bambu.TimedReport{After: time.Duration(i)*time.Second + 1234567*time.Microsecond, Raw: raw, Msg: msg})
	}
	c := bambu.NewCapture("layerdeck test", 60*time.Second, time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC), reports)
	if string(c.GetVersion) != string(version) || string(c.Pushall) != string(full) || len(c.Deltas) != 4 ||
		c.Deltas[0].T != 1.235 || c.CapturedAt != "2026-12-13T09:00:00Z" || c.Seconds != 60 {
		t.Errorf("capture %+v", c)
	}
}
