package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	ldbambu "github.com/layerdeck/cli/internal/printer/bambu"
)

const loadDelta = `{"print":{"command":"push_status","ams":{"tray_now":"2"}}}`

func TestCaptureSortsMessagesAsPythonDoes(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p, loadDelta)

	doc, err := record(t.Context(), fakeTarget(p), 500*time.Millisecond, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Format != ldbambu.CaptureFormat || doc.Version != 1 || doc.Seconds != 0.5 {
		t.Fatalf("header = %+v", doc)
	}
	if doc.Pushall == nil || doc.GetVersion == nil {
		t.Fatalf("pushall or get_version missing: %+v", doc)
	}
	if len(doc.Deltas) == 0 || !bytes.Contains(doc.Deltas[len(doc.Deltas)-1].Message, []byte(`"tray_now":"2"`)) {
		t.Fatalf("deltas = %+v", doc.Deltas)
	}
}

func TestTheCaptureFileIsRedactedLikePythons(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p, loadDelta)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "loads.json")

	args := []string{"capture", "--host", p.Host, "--serial", p.Serial, "--mqtt-port", p.MQTTPort,
		"--timeout", "5s", "--seconds", "1", "--out", out, "--no-discover"}
	if code := run(args, io.Discard, io.Discard); code != 0 {
		t.Fatalf("exit %d", code)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{p.Serial, p.AccessCode, p.Host, "A1B2C3D4E5F60718", "3232235826"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Errorf("%q survived in the capture", secret)
		}
	}
	var doc struct {
		Format   string   `json:"format"`
		Redacted []string `json:"redacted"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Format != "layerdeck-ams-capture" || !reflect.DeepEqual(doc.Redacted, ldbambu.Redacted) {
		t.Fatalf("capture header = %+v", doc)
	}
}

func TestACaptureEndsWithAnErrorWhenTheConnectionDrops(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "loads.json")

	args := []string{"capture", "--host", p.Host, "--serial", p.Serial, "--mqtt-port", p.MQTTPort,
		"--timeout", "5s", "--seconds", "60", "--out", out, "--no-discover"}
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- run(args, io.Discard, &stderr) }()

	time.Sleep(500 * time.Millisecond) // connected and recording
	p.Close()
	select {
	case code := <-done:
		if code != 1 {
			t.Fatalf("exit %d, want 1\n%s", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the capture kept running after the printer dropped the connection")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("a truncated capture was written: %v", err)
	}
	if !bytes.Contains(stderr.Bytes(), []byte("lost")) {
		t.Errorf("stderr does not say the connection was lost:\n%s", stderr.String())
	}
}

// Ctrl-C can land after record has its recording but before the file is
// written: that is an interrupt, and nothing is written.
func TestACaptureInterruptedAfterItsRecordingWritesNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	prev := recordCapture
	recordCapture = func(context.Context, target, time.Duration, time.Duration) (captureDoc, error) {
		cancel()
		return captureDoc{Format: ldbambu.CaptureFormat, Version: 1, Deltas: []ldbambu.CaptureDelta{}}, nil
	}
	t.Cleanup(func() { recordCapture = prev })
	t.Setenv("LAYERDECK_ACCESS_CODE", "12345678")
	out := filepath.Join(t.TempDir(), "loads.json")
	var stderr strings.Builder
	args := []string{"capture", "--host", "10.0.0.5", "--serial", "X", "--out", out, "--no-discover"}
	if code := runIn(ctx, args, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "interrupted") {
		t.Errorf("exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a capture was written")
	}
}
