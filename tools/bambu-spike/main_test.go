package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
)

func spikeArgs(p *bambutest.Printer, out string) []string {
	return []string{
		"--host", p.Host, "--serial", p.Serial,
		"--mqtt-port", p.MQTTPort, "--ftps-port", p.FTPSPort,
		"--timeout", "5s", "--out", out, "--no-discover",
	}
}

func TestTheSpikePassesAgainstTheFakeAndRedactsItsReport(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "report.json")

	var stdout, stderr bytes.Buffer
	if code := run(spikeArgs(p, out), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{p.Serial, p.AccessCode, p.Host} {
		if bytes.Contains(body, []byte(secret)) || strings.Contains(stdout.String(), secret) {
			t.Errorf("%q is in the report or the summary", secret)
		}
	}
	var rep report
	if err := json.Unmarshal(body, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Format != reportFormat || len(rep.Checks) == 0 || rep.Status == nil || rep.GetVersion == nil {
		t.Fatalf("report = %+v", rep)
	}
	if !bytes.Contains(rep.GetVersion, []byte(`"01.01.00.00"`)) {
		t.Errorf("the report must keep firmware versions: %s", rep.GetVersion)
	}
	if !strings.Contains(stdout.String(), "The gate passed") {
		t.Errorf("summary:\n%s", stdout.String())
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("report mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
	}
}

func TestAPrinterWithNoFileLeavesTheGateIncomplete(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	var stdout bytes.Buffer
	if code := run(spikeArgs(p, filepath.Join(t.TempDir(), "r.json")), &stdout, io.Discard); code != 3 {
		t.Fatalf("exit %d, want 3\n%s", code, stdout.String())
	}
}

func TestAWrongAccessCodeFailsTheGate(t *testing.T) {
	p := bambutest.New(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", "00000000")
	if code := run(spikeArgs(p, filepath.Join(t.TempDir(), "r.json")), io.Discard, io.Discard); code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
}

func TestTheAccessCodeFileIsRead(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	codeFile := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(codeFile, []byte(p.AccessCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append(spikeArgs(p, filepath.Join(t.TempDir(), "r.json")), "--access-code-file", codeFile)
	if code := run(args, io.Discard, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
}

// Usage errors stop before any connection: testenv would fail the run on a
// dial to 10.0.0.5.
func TestUsageErrors(t *testing.T) {
	t.Setenv("LAYERDECK_ACCESS_CODE", "12345678")
	for _, args := range [][]string{
		{},
		{"--host", "10.0.0.5"},
		{"--serial", "X", "--no-discover"},
		{"--serial", "X", "--discover-seconds", "61"},
		{"discover", "--seconds", "0"},
		{"discover", "--seconds", "61"},
		{"discover", "stray"},
		{"--host", "10.0.0.5", "--serial", "X", "--pin", "abc"},
		{"--host", "10.0.0.5", "--serial", "X", "--clients", "9"},
		{"--host", "10.0.0.5", "--serial", "X", "--timeout", "0s"},
		{"--host", "10.0.0.5", "--serial", "X", "stray"},
		{"--access-code", "12345678"},
		{"capture", "--host", "10.0.0.5", "--serial", "X", "--seconds", "1801", "--out", "x.json"},
		{"capture", "--host", "10.0.0.5", "--serial", "X", "--seconds", "0", "--out", "x.json"},
		{"capture", "--host", "10.0.0.5", "--serial", "X"},
	} {
		if code := run(args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
	t.Setenv("LAYERDECK_ACCESS_CODE", "")
	if code := run([]string{"--host", "10.0.0.5", "--serial", "X"}, io.Discard, io.Discard); code != 2 {
		t.Errorf("no access code: exit %d, want 2", code)
	}
}

func TestExitCodes(t *testing.T) {
	for _, c := range []struct {
		checks []check
		want   int
	}{
		{[]check{{Gate: true, Status: pass}, {Status: fail}}, 0},
		{[]check{{Gate: true, Status: skip}, {Gate: true, Status: pass}}, 3},
		{[]check{{Gate: true, Status: skip}, {Gate: true, Status: fail}}, 1},
		{[]check{{Gate: false, Status: skip}}, 0},
	} {
		if got := exitCode(c.checks); got != c.want {
			t.Errorf("exitCode(%+v) = %d, want %d", c.checks, got, c.want)
		}
	}
}

func TestAnExistingReportKeepsNoLooseMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes are not enforced on Windows")
	}
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.json")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "report.json")
	if err := os.Symlink(target, out); err != nil {
		t.Fatal(err)
	}
	run(spikeArgs(p, out), io.Discard, io.Discard)
	fi, err := os.Lstat(out)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("report = %v, %v; want a regular 0600 file in place of the symlink", fi.Mode(), err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old" {
		t.Errorf("the symlink's target was written: %q", b)
	}
	plain := filepath.Join(dir, "plain.json")
	if err := os.WriteFile(plain, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(plain, 0o644); err != nil {
		t.Fatal(err)
	}
	run(spikeArgs(p, plain), io.Discard, io.Discard)
	if fi, err := os.Stat(plain); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("existing file mode = %v, %v; want 0600", fi.Mode().Perm(), err)
	}
}

func TestTheDefaultTimeoutCoversAWholeDownload(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	o := addCommon(fs)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if o.timeout != 60*time.Second {
		t.Errorf("default --timeout = %s, want 60s", o.timeout)
	}
	if u := fs.Lookup("timeout").Usage; !strings.Contains(u, "each whole download") {
		t.Errorf("--timeout help = %q", u)
	}
}

// The serial is typed by hand, in any case; the certificate and the replies
// carry it in the printer's.
func TestALowercaseSerialIsRedactedFromTheReport(t *testing.T) {
	p := bambutest.New(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "report.json")
	args := spikeArgs(p, out)
	args[3] = strings.ToLower(p.Serial) // --serial's value
	args = append(args, "--timeout", "1s")
	if strings.ToLower(p.Serial) == p.Serial {
		t.Fatal("the test serial has no uppercase letter")
	}
	run(args, io.Discard, io.Discard)
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"subject_cn"`)) {
		t.Fatalf("the report has no certificate subject to test:\n%s", body)
	}
	for _, s := range []string{p.Serial, strings.ToLower(p.Serial)} {
		if bytes.Contains(body, []byte(s)) {
			t.Errorf("%q is in the report", s)
		}
	}
}
