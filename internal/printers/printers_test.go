package printers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// Distinctive secrets: none may appear in any output.
const (
	accessCode     = "ACCESS-73311"
	accessCodeFile = "/secret/place/code-88213.txt"
	certSHA        = "c0ffee00aa11bb22cc33dd44ee55ff66778899aabbccddeeff00112233445566"
	ftpsCertSHA    = "f7f7f7f700000000111111112222222233333333444444445555555566666666"
	caFile         = "/secret/place/ca-99120.pem"
)

var testPrinters = []config.Printer{
	{Serial: "sn1", Name: "Workshop", IP: "192.168.1.50", AccessCode: accessCode, CertSHA256: certSHA, FTPSCertSHA256: ftpsCertSHA},
	{Serial: "SN3", IP: "192.168.1.70", AccessCodeFile: accessCodeFile, CAFile: caFile},
	{Serial: "SN0"},
}

var testFound = []driver.Found{
	{Serial: "SN2", Address: "192.168.1.60", Model: "C12", Name: "Garage", Connection: "cloud", Bound: "yes", Firmware: "01.09.00.00"},
	{Serial: "SN1", Address: "192.168.1.51", Model: "N7", Name: "P2S Combo", Connection: "lan", Bound: "no", Firmware: "01.03.00.00"},
}

// useConfig writes printers to a config of the test's own.
func useConfig(t *testing.T, printers []config.Printer) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.v2.json")
	t.Cleanup(config.SetPath(path))
	if err := config.Save(config.Config{Server: "https://example.test", Printers: printers}); err != nil {
		t.Fatal(err)
	}
	return path
}

// fake is a discover func that answers found and err, and records the wait.
func fake(found []driver.Found, err error, wait *time.Duration) Discover {
	return func(_ context.Context, d time.Duration) ([]driver.Found, error) {
		if wait != nil {
			*wait = d
		}
		return found, err
	}
}

func command(t *testing.T, d Discover, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = Command(t.Context(), args, d, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestMergeJoinsByTheSerialWithoutRegardToCase(t *testing.T) {
	got := Merge(testPrinters, testFound)
	var serials []string
	for _, p := range got {
		serials = append(serials, p.Serial)
	}
	if !reflect.DeepEqual(serials, []string{"SN0", "sn1", "SN2", "SN3"}) {
		t.Fatalf("serials %q", serials)
	}
	want := Printer{Serial: "sn1", Name: "Workshop", Model: "N7", Address: "192.168.1.50", AnnouncedAddress: "192.168.1.51",
		Heard: true, InConfig: true, Connection: "lan", Bound: "no", Firmware: "01.03.00.00", CertPinned: true, AccessCode: "set"}
	if got[1] != want {
		t.Errorf("sn1 = %+v", got[1])
	}
	want = Printer{Serial: "SN2", Name: "Garage", Model: "C12", Address: "192.168.1.60", AnnouncedAddress: "192.168.1.60",
		Heard: true, Connection: "cloud", Bound: "yes", Firmware: "01.09.00.00", AccessCode: "not set"}
	if got[2] != want {
		t.Errorf("SN2 = %+v", got[2])
	}
	if p := got[3]; p.Heard || !p.InConfig || p.AccessCode != "set" || p.CertPinned || !p.caFile || p.Address != "192.168.1.70" {
		t.Errorf("SN3 = %+v", p)
	}
	// A serial listed twice in the config is one row, the first entry's.
	twice := Merge([]config.Printer{{Serial: "A", Name: "first"}, {Serial: "a", Name: "second"}}, nil)
	if len(twice) != 1 || twice[0].Name != "first" {
		t.Errorf("twice = %+v", twice)
	}
}

func TestTheTextListsEveryPrinterAndWhereItWasFound(t *testing.T) {
	useConfig(t, testPrinters)
	code, out, errOut := command(t, fake(testFound, nil, nil))
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	want := `SN0 (in the config, NOT HEARD)
  name:           none
  model:          not heard
  address:        none in the config
  mode:           not heard
  Bambu account:  not heard
  firmware:       not heard
  certificate:    not pinned
  access code:    not set

sn1 (in the config, heard)
  name:           Workshop
  model:          N7
  address:        192.168.1.50 in the config, but the printer announces 192.168.1.51
  mode:           LAN only
  Bambu account:  not bound
  firmware:       01.03.00.00
  certificate:    pinned
  access code:    set

SN2 (heard, NOT IN THE CONFIG)
  name:           Garage
  model:          C12
  address:        192.168.1.60 (announced)
  mode:           cloud
  Bambu account:  bound
  firmware:       01.09.00.00

SN3 (in the config, NOT HEARD)
  name:           none
  model:          not heard
  address:        192.168.1.70
  mode:           not heard
  Bambu account:  not heard
  firmware:       not heard
  certificate:    not pinned (a CA file checks it)
  access code:    set (in a file, not checked)
`
	if out != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", out, want)
	}
	if errOut != "listening for printer announcements for 8 s…\n" {
		t.Errorf("stderr %q", errOut)
	}
}

// A printer heard without the headers: its settings are not said, which
// is not the same as not heard.
func TestAHeardPrinterThatSaysNothingIsNotSaid(t *testing.T) {
	useConfig(t, []config.Printer{{Serial: "SN1", IP: "192.168.1.50", AccessCode: accessCode}})
	code, out, _ := command(t, fake([]driver.Found{{Serial: "sn1", Address: "192.168.1.50"}}, nil, nil))
	for _, want := range []string{"SN1 (in the config, heard)", "address:        192.168.1.50\n", "model:          not said",
		"mode:           not said", "Bambu account:  not said", "firmware:       not said"} {
		if !strings.Contains(out, want) {
			t.Errorf("exit %d, stdout lacks %q:\n%s", code, want, out)
		}
	}
}

func TestJSONHasStableKeysAndNothingElseOnStdout(t *testing.T) {
	useConfig(t, testPrinters)
	code, out, errOut := command(t, fake(testFound, nil, nil), "--json")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("stdout is not a JSON array: %v\n%s", err, out)
	}
	if len(rows) != 4 {
		t.Fatalf("%d rows", len(rows))
	}
	keys := []string{"access_code", "address", "announced_address", "bound", "cert_pinned", "connection",
		"firmware", "heard", "in_config", "model", "name", "serial"}
	for _, row := range rows {
		var got []string
		for k := range row {
			got = append(got, k)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, keys) {
			t.Errorf("keys %q", got)
		}
	}
	want := map[string]any{"serial": "sn1", "name": "Workshop", "model": "N7", "address": "192.168.1.50",
		"announced_address": "192.168.1.51", "heard": true, "in_config": true, "connection": "lan", "bound": "no",
		"firmware": "01.03.00.00", "cert_pinned": true, "access_code": "set"}
	if !reflect.DeepEqual(rows[1], want) {
		t.Errorf("sn1 = %v", rows[1])
	}
	if rows[0]["connection"] != "" || rows[0]["heard"] != false || rows[0]["access_code"] != "not set" {
		t.Errorf("SN0 = %v", rows[0])
	}
}

func TestTheWaitIsEightSecondsUnlessGiven(t *testing.T) {
	useConfig(t, nil)
	for _, c := range []struct {
		args []string
		want time.Duration
	}{
		{nil, 8 * time.Second}, {[]string{"--seconds", "1"}, time.Second}, {[]string{"--seconds=60", "--json"}, time.Minute},
	} {
		var wait time.Duration
		if code, _, errOut := command(t, fake(testFound, nil, &wait), c.args...); code != 0 || wait != c.want {
			t.Errorf("%q: exit %d, wait %s (stderr %q)", c.args, code, wait, errOut)
		}
	}
}

func TestUsageErrorsExitTwoAndListenToNothing(t *testing.T) {
	useConfig(t, testPrinters)
	for _, args := range [][]string{
		{"--seconds", "0"}, {"--seconds", "61"}, {"--seconds", "abc"}, {"--seconds", "1.5"}, {"--seconds"},
		{"--seconds="}, {"--json=yes"}, {"SN1"}, {"--verbose"},
	} {
		called := false
		d := func(context.Context, time.Duration) ([]driver.Found, error) { called = true; return nil, nil }
		code, out, errOut := command(t, d, args...)
		if code != 2 || called || out != "" || !strings.Contains(errOut, "usage: layerdeck printers") {
			t.Errorf("%q: exit %d, listened %v, stdout %q, stderr %q", args, code, called, out, errOut)
		}
	}
	for _, arg := range []string{"-h", "--help"} {
		if code, out, _ := command(t, fake(nil, nil, nil), "--json", arg); code != 0 || out != usage {
			t.Errorf("%s: exit %d, stdout %q", arg, code, out)
		}
	}
}

func TestNothingHeardNamesTheCausesOnStderr(t *testing.T) {
	useConfig(t, testPrinters)
	code, out, errOut := command(t, fake(nil, nil, nil))
	if code != 0 || !strings.Contains(out, "sn1 (in the config, NOT HEARD)") {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	for _, want := range []string{"No printer announced itself", "off, or on another network",
		"allow UDP 2021 from the local network", "LAN-only mode (Settings, Network)"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q: %q", want, errOut)
		}
	}
	if strings.Contains(out, "No printer announced") {
		t.Error("the note went to stdout")
	}
	// Something heard: no note.
	if _, _, errOut := command(t, fake(testFound, nil, nil)); strings.Contains(errOut, "No printer announced") {
		t.Errorf("stderr %q", errOut)
	}
	// Nothing configured, nothing heard.
	useConfig(t, nil)
	if code, out, _ := command(t, fake(nil, nil, nil)); code != 0 || out != "No printers: none in the config, none heard.\n" {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if code, out, _ := command(t, fake(nil, nil, nil), "--json"); code != 0 || out != "[]\n" {
		t.Errorf("--json: exit %d, stdout %q", code, out)
	}
}

func TestAListenerThatCannotStartStillListsTheConfig(t *testing.T) {
	useConfig(t, testPrinters)
	failed := errors.New("could not listen for printer announcements on UDP 2021 (in use)")
	for _, args := range [][]string{nil, {"--json"}} {
		code, out, errOut := command(t, fake(nil, failed, nil), args...)
		if code != 1 || !strings.Contains(out, "sn1") || !strings.Contains(out, "SN3") {
			t.Errorf("%q: exit %d, stdout %q", args, code, out)
		}
		if len(args) > 0 {
			var rows []Printer
			if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 3 {
				t.Errorf("--json: stdout is not only the array (%v): %q", err, out)
			}
		}
		if !strings.Contains(errOut, failed.Error()) || strings.Contains(errOut, "No printer announced") {
			t.Errorf("%q: stderr %q", args, errOut)
		}
	}
}

func TestABrokenConfigNamesItsFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.v2.json")
	t.Cleanup(config.SetPath(path))
	if err := os.WriteFile(path, []byte(`{"version":2,"printers":"invalid"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	called := false
	d := func(context.Context, time.Duration) ([]driver.Found, error) { called = true; return nil, nil }
	code, out, errOut := command(t, d)
	if code != 1 || called || out != "" || !strings.Contains(errOut, path) {
		t.Errorf("exit %d, listened %v, stdout %q, stderr %q", code, called, out, errOut)
	}
	// A config that is a folder: the error is the OS's, and the path is added.
	t.Cleanup(config.SetPath(t.TempDir()))
	if code, _, errOut := command(t, d); code != 1 || !strings.Contains(errOut, config.Path()) {
		t.Errorf("a folder: exit %d, stderr %q", code, errOut)
	}
}

// No access code, access code file, fingerprint or CA file from the config
// reaches any output, in any mode.
func TestNoSecretIsEverPrinted(t *testing.T) {
	useConfig(t, testPrinters)
	for _, d := range []Discover{fake(testFound, nil, nil), fake(nil, nil, nil), fake(nil, errors.New("no listener"), nil)} {
		for _, args := range [][]string{nil, {"--json"}, {"--help"}} {
			_, out, errOut := command(t, d, args...)
			for _, secret := range []string{accessCode, accessCodeFile, certSHA, certSHA[:16], ftpsCertSHA, ftpsCertSHA[:16], caFile, "88213", "99120"} {
				if strings.Contains(out+errOut, secret) {
					t.Errorf("%q printed %q", args, secret)
				}
			}
		}
	}
}

// With nothing configured and no listener, "none heard" would be wrong:
// nothing could be heard.
func TestNoListenerAndNoConfigSaysNothingCouldBeHeard(t *testing.T) {
	useConfig(t, nil)
	code, out, _ := command(t, fake(nil, errors.New("no listener"), nil))
	if code != 1 || out != "No printers in the config, and none could be heard: the listener did not start.\n" {
		t.Errorf("exit %d, stdout %q", code, out)
	}
}

// The config is typed by a person but may be pasted from anywhere: its
// text reaches the terminal as the network's does, without controls.
func TestConfigTextCannotCarryTerminalControls(t *testing.T) {
	useConfig(t, []config.Printer{{Serial: "SN\u202e9", Name: "x\x1b]0;pwned\x07y\u202egnp", IP: "192.168.1.5\x1b[2J"}})
	for _, args := range [][]string{nil, {"--json"}} {
		_, out, errOut := command(t, fake(testFound, nil, nil), args...)
		text := out + errOut
		if len(args) > 0 {
			var rows []Printer
			if err := json.Unmarshal([]byte(out), &rows); err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(rows)
			text = string(raw)
		}
		for _, bad := range []string{"\x1b", "\x07", "\u202e"} {
			if strings.Contains(text, bad) {
				t.Errorf("%q: output carries %q: %q", args, bad, text)
			}
		}
		for _, want := range []string{"SN9", "x]0;pwnedygnp", "192.168.1.5[2J"} {
			if !strings.Contains(text, want) {
				t.Errorf("%q: output lacks %q: %q", args, want, text)
			}
		}
	}
}

// A configured printer without an address shows the announced one as
// announced, never as the config's.
func TestTheAnnouncedAddressIsNeverTheConfigs(t *testing.T) {
	useConfig(t, []config.Printer{{Serial: "SN1", AccessCode: accessCode}})
	heard := []driver.Found{{Serial: "SN1", Address: "192.168.1.9"}}
	_, out, _ := command(t, fake(heard, nil, nil))
	if !strings.Contains(out, "address:        192.168.1.9 (announced; none in the config)\n") {
		t.Errorf("stdout %q", out)
	}
	_, out, _ = command(t, fake(heard, nil, nil), "--json")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("%v: %q", err, out)
	}
	if rows[0]["address"] != "" || rows[0]["announced_address"] != "192.168.1.9" || rows[0]["in_config"] != true {
		t.Errorf("row %v", rows[0])
	}
}

// A serial listed twice shows the first entry and says so; printers with
// no serial are each shown, never merged into one.
func TestDuplicateAndEmptySerials(t *testing.T) {
	useConfig(t, []config.Printer{
		{Serial: "SN1", Name: "first"}, {Serial: "sn1", Name: "second"},
		{Name: "no serial one", IP: "192.168.1.20"}, {Name: "no serial two", IP: "192.168.1.21"},
	})
	code, out, errOut := command(t, fake(nil, nil, nil))
	if code != 0 || !strings.Contains(errOut, "sn1 is listed twice in the config; showing the first") {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	for _, want := range []string{"name:           first", "no serial one", "no serial two"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q: %q", want, out)
		}
	}
	if strings.Contains(out, "second") || strings.Count(out, "(no serial)") != 2 {
		t.Errorf("stdout %q", out)
	}
}

// An access code in a file is not read, so the text does not claim it works.
func TestAnAccessCodeFileIsSaidToBeUnchecked(t *testing.T) {
	useConfig(t, testPrinters)
	_, out, _ := command(t, fake(testFound, nil, nil))
	if !strings.Contains(out, "access code:    set (in a file, not checked)\n") || !strings.Contains(out, "access code:    set\n") {
		t.Errorf("stdout %q", out)
	}
	_, out, _ = command(t, fake(testFound, nil, nil), "--json")
	if strings.Contains(out, "in a file") {
		t.Errorf("--json: %q", out)
	}
}
