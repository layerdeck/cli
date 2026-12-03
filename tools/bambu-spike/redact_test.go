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
