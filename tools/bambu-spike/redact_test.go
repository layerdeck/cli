package main

import (
	"encoding/json"
	"strings"
	"testing"

	ldbambu "github.com/layerdeck/cli/internal/printer/bambu"
)

func TestAReportBlanksCloudIdsAndACaptureKeepsThem(t *testing.T) {
	doc := []byte(`{"print":{"model_id":"US3e52a274cf0049","design_id":12345,"project_id":"0","profile_id":"77","task_id":"6604"}}`)
	got, err := redactReport(doc, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Print    map[string]any `json:"print"`
		Redacted []string       `json:"redacted"`
	}
	if err := json.Unmarshal(got, &v); err != nil {
		t.Fatal(err)
	}
	p := v.Print
	if p["model_id"] != "CLOUD-1" || p["design_id"] != "CLOUD-2" {
		t.Fatalf("cloud ids survived: %s", got)
	}
	// None is not an id; the printer's own counters are not cloud ids.
	if p["project_id"] != "0" || p["profile_id"] != "77" || p["task_id"] != "6604" {
		t.Fatalf("got %s", got)
	}
	if len(v.Redacted) != len(ldbambu.Redacted)+1 || v.Redacted[len(v.Redacted)-1] != cloudNote {
		t.Fatalf("redacted = %v, want the capture's list and the cloud note", v.Redacted)
	}

	capture, err := redactDocument(doc, "", nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(capture), `"model_id":"US3e52a274cf0049"`) {
		t.Fatalf("a capture keeps Python's redaction, cloud ids included: %s", capture)
	}
}

// A report keeps the values it is told to (firmware versions).
func TestKeptKeysAreNotRedacted(t *testing.T) {
	doc := []byte(`{"sw_ver":"01.01.00.00","note":"01.01.00.00","hw_ver":"AP05"}`)
	got, err := redactReport(doc, "", nil, "", "sw_ver", "hw_ver")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"sw_ver":"01.01.00.00"`) || !strings.Contains(string(got), `"note":"IP-1"`) {
		t.Fatalf("got %s", got)
	}
}
