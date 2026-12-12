package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func decode(t *testing.T, doc []byte) any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The golden is Python 1.6.12's redact() on its own synthetic capture
// (Task 2 Step 1): same placeholders, same numbering, same untouched values.
func TestRedactionMatchesPython(t *testing.T) {
	var c struct {
		Serial     string   `json:"serial"`
		IPs        []string `json:"ips"`
		AccessCode string   `json:"access_code"`
	}
	if err := json.Unmarshal(readTestdata(t, "redact_case.json"), &c); err != nil {
		t.Fatal(err)
	}
	got, err := redactDocument(readTestdata(t, "redact_in.json"), c.Serial, c.IPs, c.AccessCode)
	if err != nil {
		t.Fatal(err)
	}
	if want := readTestdata(t, "redact_want.json"); !reflect.DeepEqual(decode(t, got), decode(t, want)) {
		t.Fatalf("redaction differs from Python's\n got: %s\nwant: %s", got, want)
	}
}

func TestIPv4MatchesPythonsPattern(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.5":                       "X",
		"a 10.0.0.5:8883":                "a X:8883",
		"rtsps://192.168.1.50/streaming": "rtsps://X/streaming",
		"v1.2.3.4":                       "vX",
		"01.01.00.00":                    "X", // a firmware version: Python's quirk, kept
		"1.2.3.4.5":                      "1.2.3.4.5",
		"1234.1.1.1":                     "1234.1.1.1",
		"1.2.3.4567":                     "1.2.3.4567",
		"1.2.3":                          "1.2.3",
		".1.2.3.4":                       ".1.2.3.4",
		"1.2.3.4 and 5.6.7.8":            "X and X",
	} {
		if got := replaceIPv4(in, func(string) string { return "X" }); got != want {
			t.Errorf("replaceIPv4(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeptKeysAreNotRedacted(t *testing.T) {
	doc := []byte(`{"sw_ver":"01.01.00.00","note":"01.01.00.00","hw_ver":"AP05"}`)
	got, err := redactDocument(doc, "", nil, "", "sw_ver", "hw_ver")
	if err != nil {
		t.Fatal(err)
	}
	v := decode(t, got).(map[string]any)
	if v["sw_ver"] != "01.01.00.00" || v["note"] != "IP-1" {
		t.Fatalf("got %s", got)
	}
}

func TestNoIdentifierSurvives(t *testing.T) {
	doc := []byte(`{"print":{"sn":"SER123","ip":3232235826,"msg":"SER123 at 10.1.2.3 code 87654321","tag_uid":"00000000","tray_uuid":"A1B2"}}`)
	got, err := redactDocument(doc, "SER123", []string{"10.1.2.3"}, "87654321")
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"SER123", "10.1.2.3", "87654321", "3232235826", "A1B2"} {
		if strings.Contains(string(got), secret) {
			t.Errorf("%q survived: %s", secret, got)
		}
	}
	if !strings.Contains(string(got), `"tag_uid":"00000000"`) {
		t.Errorf("an all-zero tag (no tag) must be kept: %s", got)
	}
}

// This one rule is stricter than Python, whose pattern misses an address
// followed by a full stop.
func TestConfiguredIPBeforeFullStopIsRedacted(t *testing.T) {
	doc := []byte(`{"error":"connect to 10.0.0.9. Then 10.0.0.9: refused."}`)
	got, err := redactDocument(doc, "", []string{"10.0.0.9"}, "")
	if err != nil {
		t.Fatal(err)
	}
	v := decode(t, got).(map[string]any)
	if want := "connect to IP-1. Then IP-1: refused."; v["error"] != want {
		t.Fatalf("error = %q, want %q", v["error"], want)
	}
}

func TestLongerConfiguredIPWinsOverItsPrefix(t *testing.T) {
	doc := []byte(`{"error":"10.0.0.10. and 10.0.0.1."}`)
	got, err := redactDocument(doc, "", []string{"10.0.0.1", "10.0.0.10"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "IP-2. and IP-1."; decode(t, got).(map[string]any)["error"] != want {
		t.Fatalf("got %s, want error %q", got, want)
	}
}

// The gap that stays, as Python has it: only the configured addresses are
// found before a full stop.
func TestUnconfiguredIPBeforeFullStopIsLeftAsPythonLeavesIt(t *testing.T) {
	doc := []byte(`{"error":"connect to 10.0.0.77."}`)
	got, err := redactDocument(doc, "", []string{"10.0.0.9"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if want := "connect to 10.0.0.77."; decode(t, got).(map[string]any)["error"] != want {
		t.Fatalf("got %s, want error %q", got, want)
	}
}

func TestExistingRedactedKeyIsReplaced(t *testing.T) {
	doc := []byte(`{"a":"1","redacted":["old 10.0.0.5"],"b":{"redacted":"inner"},"ip":"10.0.0.6"}`)
	got, err := redactDocument(doc, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(got), `"redacted":`); n != 2 { // top level, and the nested one under "b"
		t.Fatalf("%d redacted keys, want 2 (top level and nested): %s", n, got)
	}
	v := decode(t, got).(map[string]any)
	var want []any
	for _, s := range redactedList {
		want = append(want, s)
	}
	if !reflect.DeepEqual(v["redacted"], want) {
		t.Fatalf("redacted = %v, want redactedList", v["redacted"])
	}
	if v["b"].(map[string]any)["redacted"] != "inner" || v["ip"] != "IP-2" || v["a"] != "1" {
		t.Fatalf("other members changed (numbering follows Python, which walks the old list first): %s", got)
	}
	// As the only member and as the last.
	for _, in := range []string{`{"redacted":[]}`, `{"x":1,"redacted":null}`} {
		out, err := redactDocument([]byte(in), "", nil, "")
		if err != nil || strings.Count(string(out), `"redacted":`) != 1 {
			t.Fatalf("%s -> %s, %v", in, out, err)
		}
	}
}

// The literal replace works only at an address boundary. Anything else is left
// to the Python scan, which redacts a neighbouring address whole, to its own
// placeholder, and does not leave a digit of it behind.
func TestConfiguredIPInsideAnotherAddressIsRedactedWhole(t *testing.T) {
	for in, want := range map[string]string{
		"10.0.0.91 up":        "IP-2 up",     // not "IP-11 up"
		"110.0.0.9 up":        "IP-2 up",     // not "1IP-1 up"
		"10.0.0.9.5":          "10.0.0.9.5",  // not an address: Python leaves it, and not "IP-1.5"
		"at 10.0.0.9.":        "at IP-1.",    // the sentence case
		"at 10.0.0.9":         "at IP-1",     // the end of the string
		"10.0.0.9.x 10.0.0.9": "IP-1.x IP-1", // a dot and a non-digit
	} {
		doc, err := json.Marshal(map[string]string{"m": in})
		if err != nil {
			t.Fatal(err)
		}
		got, err := redactDocument(doc, "", []string{"10.0.0.9"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if m := decode(t, got).(map[string]any)["m"]; m != want {
			t.Errorf("%q -> %q, want %q", in, m, want)
		}
	}
}

func TestSerialIsRedactedWhateverItsCase(t *testing.T) {
	r := newRedactor("01p00a000000001", nil, "")
	got := r.text("CN=01P00A000000001, topic device/01p00a000000001/report, again 01P00a000000001")
	want := "CN=SERIAL, topic device/SERIAL/report, again SERIAL"
	if got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got := newRedactor("", nil, "").text("abc"); got != "abc" {
		t.Errorf("no serial: %q", got)
	}
}

func TestAReportBlanksCloudIdsAndACaptureKeepsThem(t *testing.T) {
	doc := []byte(`{"print":{"model_id":"US3e52a274cf0049","design_id":12345,"project_id":"0","profile_id":"77","task_id":"6604"}}`)
	got, err := redactReport(doc, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	p := decode(t, got).(map[string]any)["print"].(map[string]any)
	if p["model_id"] != "CLOUD-1" || p["design_id"] != "CLOUD-2" {
		t.Fatalf("cloud ids survived: %s", got)
	}
	// None is not an id; the printer's own counters are not cloud ids.
	if p["project_id"] != "0" || p["profile_id"] != "77" || p["task_id"] != "6604" {
		t.Fatalf("got %s", got)
	}
	list := decode(t, got).(map[string]any)["redacted"].([]any)
	if len(list) != len(redactedList)+1 || list[len(list)-1] != cloudNote {
		t.Fatalf("redacted = %v, want redactedList and the cloud note", list)
	}

	capture, err := redactDocument(doc, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(capture), `"model_id":"US3e52a274cf0049"`) {
		t.Fatalf("a capture keeps Python's redaction, cloud ids included: %s", capture)
	}
}
