package ams

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// printing makes the fake printer report a job of plate 1 named Cube, and
// puts fixture's 3MF where Bambu Studio sends it.
func (w *world) printing(fixture string) {
	w.t.Helper()
	var full map[string]any
	_ = json.Unmarshal(pushall(w.t), &full)
	pr := full["print"].(map[string]any)
	pr["gcode_state"], pr["task_id"], pr["subtask_name"], pr["gcode_file"] = "RUNNING", "6604", "Cube", "/data/Metadata/plate_1.gcode"
	snapshot, _ := json.Marshal(full)
	w.printer.SetSnapshot(snapshot)
	if fixture != "" {
		data, err := os.ReadFile("../../testdata/preview/" + fixture + ".3mf")
		if err != nil {
			w.t.Fatal(err)
		}
		w.printer.PutFile("/cache/Cube.gcode.3mf", data)
	}
}

func TestAPreviewTestSavesTheJobsPlateImage(t *testing.T) {
	w := newWorld(t)
	w.printing("one_plate")
	ctl := controltest.Start(t)
	out := filepath.Join(t.TempDir(), "plate.png")
	code, stdout, errOut := w.run(control.Path(), "--serial", w.printer.Serial, "--preview-test", out)
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, stdout, errOut)
	}
	png, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(png); hex.EncodeToString(sum[:]) != "bc413fe71a159db35423fbf26aba7f7736f50a571e72a352e0f7f72a6f609648" {
		t.Errorf("the PNG is not the plate image")
	}
	size, _ := os.Stat("../../testdata/preview/one_plate.3mf")
	want := "job: state 'RUNNING', task_id '6604', subtask_name 'Cube', gcode_file '/data/Metadata/plate_1.gcode'\n" +
		"slicer grams by filament: [10.5, 3.25]\n" +
		"read Metadata/plate_1.png from /cache/Cube.gcode.3mf (" + strconv.FormatInt(size.Size(), 10) + " bytes) by ranged reads (REST)\n" +
		"saved " + strconv.Itoa(len(png)) + " bytes"
	if !strings.HasPrefix(stdout, want) || !strings.HasSuffix(stdout, " to "+out+"\n") {
		t.Errorf("stdout\n%s\nwant\n%s…", stdout, want)
	}
	if got := ctl.Steps(); len(got) != 2 {
		t.Errorf("steps %q", got)
	}
	if len(w.api.sent()) != 0 {
		t.Error("a preview test sent the trays")
	}
	w.noSecret(stdout, errOut)
}

func TestAPreviewPathIsReadWithoutAskingTheJob(t *testing.T) {
	w := newWorld(t)
	w.printing("")
	data, _ := os.ReadFile("../../testdata/preview/grams_only.3mf")
	w.printer.PutFile("/cache/other.3mf", data)
	w.printer.Refuse("REST")
	out := filepath.Join(t.TempDir(), "plate.png")
	code, stdout, _ := w.run("", "--serial", w.printer.Serial, "--preview-test", out, "--preview-path", "/cache/other.3mf")
	if code != 1 || stdout != "slicer grams by filament: [4.5, 0.0, 7.0]\nno image on this plate\n" {
		t.Errorf("exit %d, stdout %q", code, stdout)
	}
	w.noRequest()
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("a file was written")
	}
}

func TestAPreviewTestSaysWhereItLooked(t *testing.T) {
	w := newWorld(t)
	w.printing("")
	w.printer.PutFile("/cache/a.gcode.3mf", []byte("x"))
	code, stdout, _ := w.run("", "--serial", w.printer.Serial, "--preview-test", filepath.Join(t.TempDir(), "p.png"))
	for _, want := range []string{
		"no preview: the job's 3MF is not on the printer\n",
		"  tried /cache/Cube.gcode.3mf\n  tried /Cube.gcode.3mf\n",
		"  /cache holds 1 entries: a.gcode.3mf\n  / holds 0 entries: -\n",
	} {
		if code != 1 || !strings.Contains(stdout, want) {
			t.Errorf("exit %d, stdout lacks %q:\n%s", code, want, stdout)
		}
	}
}

func TestAPreviewTestSaysWhyTheSlicerCacheHadNothing(t *testing.T) {
	w := newWorld(t)
	w.printing("")
	w.localPreview = func(context.Context, driver.Job) (driver.Preview, error) {
		return driver.Preview{}, errors.New("no matching slice in the local slicer cache")
	}
	code, stdout, _ := w.run("", "--serial", w.printer.Serial, "--preview-test", filepath.Join(t.TempDir(), "p.png"))
	want := "  this computer's slicer cache: no matching slice in the local slicer cache\n"
	if code != 1 || !strings.Contains(stdout, want) {
		t.Errorf("exit %d, stdout lacks %q:\n%s", code, want, stdout)
	}
}

func TestAPreviewTestOfAPrinterWithNoJob(t *testing.T) {
	w := newWorld(t)
	code, stdout, errOut := w.run("", "--serial", w.printer.Serial, "--preview-test", filepath.Join(t.TempDir(), "p.png"))
	want := "job: state None, task_id None, subtask_name None, gcode_file None\n" +
		"the printer names no job. Start a print, or pass --preview-path /cache/NAME.gcode.3mf\n"
	if code != 1 || stdout != want || errOut != "" {
		t.Errorf("exit %d, stdout %q, stderr %q", code, stdout, errOut)
	}
}

// The FTPS server's certificate, when it is not a pinned one, is decided
// on as the printer's own and pinned for previews only.
func TestAnFTPSCertificateIsTrustedForPreviews(t *testing.T) {
	w := newWorld(t)
	w.printing("one_plate")
	other := strings.Repeat("cd", 32)
	w.unpinned(other)
	fp := pinOf(w.printer)
	out := filepath.Join(t.TempDir(), "p.png")
	args := []string{"--serial", w.printer.Serial, "--preview-test", out, "--preview-path", "/cache/Cube.gcode.3mf"}
	code, _, errOut := w.run("", args...)
	want := "the FTPS server of printer " + w.printer.Serial + " presents a certificate that is not pinned (sha256 " + fp +
		"), so the access code was not sent. Run this in a terminal to review it, or trust it with: /opt/ld/layerdeck ams --serial " +
		w.printer.Serial + " --preview-test " + out + " --preview-path /cache/Cube.gcode.3mf --trust-new-cert " + fp
	if code != 1 || !strings.Contains(errOut, want) {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	w.tty, w.stdin = true, "y\n"
	code, _, errOut = w.run("", args...)
	if code != 0 || !strings.Contains(errOut, "no FTPS certificate is pinned yet") ||
		!strings.Contains(errOut, "Trust it for reading plate previews? [y/N] ") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if p := w.config().Printers[0]; p.FTPSCertSHA256 != fp || p.CertSHA256 != other {
		t.Errorf("pins %q (ftps), %q (mqtt)", p.FTPSCertSHA256, p.CertSHA256)
	}
}

// A changed FTPS pin is refused without --repin, even with
// --trust-new-cert, as a changed MQTT pin is. With --repin the new
// certificate is decided on, and the prompt says it changed.
func TestAChangedFTPSCertificateNeedsRepin(t *testing.T) {
	w := newWorld(t)
	w.printing("one_plate")
	other := strings.Repeat("cd", 32)
	w.unpinned(other)
	cfg := w.config()
	cfg.Printers[0].FTPSCertSHA256 = strings.Repeat("ef", 32)
	w.save(cfg)
	fp := pinOf(w.printer)
	out := filepath.Join(t.TempDir(), "p.png")
	args := []string{"--serial", w.printer.Serial, "--preview-test", out, "--preview-path", "/cache/Cube.gcode.3mf"}

	w.tty, w.stdin = true, "y\n"
	code, _, errOut := w.run("", append(args, "--trust-new-cert", fp)...)
	want := "the FTPS server of printer " + w.printer.Serial + " presented a different certificate than the one pinned for it (sha256 " +
		fp + "). Not sending the access code. If you replaced or reset the printer, run: /opt/ld/layerdeck ams --serial " +
		w.printer.Serial + " --preview-test " + out + " --preview-path /cache/Cube.gcode.3mf --repin"
	if code != 1 || !strings.Contains(errOut, want) || strings.Contains(errOut, "[y/N]") {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if p := w.config().Printers[0]; p.FTPSCertSHA256 != strings.Repeat("ef", 32) {
		t.Fatalf("the FTPS pin was replaced without --repin: %q", p.FTPSCertSHA256)
	}

	w.tty, w.stdin = false, ""
	code, _, errOut = w.run("", append(args, "--repin")...)
	want = "trust it with: /opt/ld/layerdeck ams --serial " + w.printer.Serial + " --preview-test " + out +
		" --preview-path /cache/Cube.gcode.3mf --repin --trust-new-cert " + fp
	if code != 1 || !strings.Contains(errOut, want) {
		t.Fatalf("--repin without a terminal: exit %d, stderr %q", code, errOut)
	}

	w.tty, w.stdin = true, "y\n"
	code, _, errOut = w.run("", append(args, "--repin")...)
	if code != 0 || !strings.Contains(errOut, "presents a different certificate than the one pinned for it, with sha256\n  "+fp) ||
		!strings.Contains(errOut, "Trust the new one for reading plate previews? [y/N] ") {
		t.Fatalf("--repin: exit %d, stderr %q", code, errOut)
	}
	if p := w.config().Printers[0]; p.FTPSCertSHA256 != fp || p.CertSHA256 != other {
		t.Errorf("pins %q (ftps), %q (mqtt)", p.FTPSCertSHA256, p.CertSHA256)
	}
}

func TestPreviewUsageErrors(t *testing.T) {
	w := newWorld(t)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--preview-path", "/cache/x.3mf"}, "--preview-path goes with --preview-test"},
		{[]string{"--preview-test", "p.png", "--capture", "c.json", "--serial", w.printer.Serial}, "--preview-test reads one printer: pass --serial, without --from-file or --capture"},
		{[]string{"--preview-test", "p.png", "--serial", w.printer.Serial, "--from-file", "r.json"}, "--preview-test reads one printer"},
	} {
		code, _, errOut := w.run("", c.args...)
		if code != 2 || !strings.Contains(errOut, c.want) {
			t.Errorf("%q: exit %d, stderr %q", c.args, code, errOut)
		}
	}
}

func TestAPreviewTestFallsBackToLocalSlicerCache(t *testing.T) {
	w := newWorld(t)
	w.printing("")
	pngBytes := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00, 0x02,
	}
	w.localPreview = func(_ context.Context, job driver.Job) (driver.Preview, error) {
		if job.Name != "Cube" || job.File != "/data/Metadata/plate_1.gcode" {
			t.Errorf("job = %+v", job)
		}
		return driver.Preview{
			PNG:       pngBytes,
			Kind:      "rendered",
			FilamentG: []float64{19.87},
			Path:      "/tmp/bamboo_model/Wed_Dec_16/20_28_30#1#1/Metadata/.1.0.gcode",
			Member:    "toolpath",
		}, nil
	}
	out := filepath.Join(t.TempDir(), "local.png")
	code, stdout, errOut := w.run("", "--serial", w.printer.Serial, "--preview-test", out)
	if code != 0 || errOut != "" {
		t.Fatalf("exit %d, stdout=%q, stderr=%q", code, stdout, errOut)
	}
	for _, want := range []string{
		"slicer grams by filament: [19.87]\n",
		"read toolpath from local slicer cache /tmp/bamboo_model/Wed_Dec_16/20_28_30#1#1/Metadata/.1.0.gcode\n",
		"saved 24 bytes, 2x2 px to " + out + "\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
}
