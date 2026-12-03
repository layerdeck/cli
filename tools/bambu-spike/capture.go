package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"sync"
	"time"

	"github.com/layerdeck/bambu-mqtt/mqtt"

	"github.com/layerdeck/cli/internal/version"
)

// Python's capture (layerdeck_ams.py 1.6.12: CAPTURE_FORMAT,
// CAPTURE_SECONDS, MAX_CAPTURE_SECONDS, CONNECT_TIMEOUT and record()).
const (
	captureFormat         = "layerdeck-ams-capture"
	defaultCaptureSeconds = 60
	maxCaptureSeconds     = 1800
	connectWait           = 20 * time.Second
)

type delta struct {
	T       float64         `json:"t"`
	Message json.RawMessage `json:"message"`
}

type captureDoc struct {
	Format        string          `json:"format"`
	Version       int             `json:"version"`
	ScriptVersion string          `json:"script_version"`
	CapturedAt    string          `json:"captured_at"`
	Seconds       float64         `json:"seconds"`
	Pushall       json.RawMessage `json:"pushall"`
	GetVersion    json.RawMessage `json:"get_version"`
	Deltas        []delta         `json:"deltas"`
}

type timed struct {
	at      time.Duration
	payload []byte
	msg     map[string]any
}

// record connects as a sync does and keeps every message: it waits for the
// full report (up to wait), then for seconds more. The first get_version
// reply and the first full report are kept apart, and every other message
// is a delta timed from the start, as Python's record() sorts them.
func record(ctx context.Context, t target, seconds, wait time.Duration) (captureDoc, error) {
	var (
		mu   sync.Mutex
		msgs []timed
		full bool
	)
	var started time.Time // set under mu once the topic is subscribed, as Python starts its clock after connecting
	lost := make(chan error, 1)
	// Connect returns before the report topic is subscribed; a get_version
	// sent in that gap loses its reply (see runMQTT), so wait for OnConnect.
	ready := make(chan error, 1)
	client := mqtt.New(mqtt.Options{
		Host: t.Host, AccessCode: t.AccessCode, Serial: t.Serial, Port: t.MQTTPort,
		ClientID:       clientID(),
		TLSConfig:      (&recorder{}).config("mqtt", t.Pin, t.LegacyCiphers),
		Dialer:         t.Dialer,
		ConnectTimeout: t.Timeout,
		OnConnect: func(err error) {
			select {
			case ready <- err:
			default:
			}
		},
		OnConnectionLost: func(err error) {
			select {
			case lost <- err:
			default:
			}
		},
		OnReport: func(p []byte) {
			var msg map[string]any
			if json.Unmarshal(p, &msg) != nil {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			var at time.Duration
			if !started.IsZero() { // a report that beats the ready signal counts as time 0
				at = time.Since(started)
			}
			msgs = append(msgs, timed{at, append([]byte(nil), p...), msg})
			if isFullReport(msg) {
				full = true
			}
		},
	})
	if err := client.Connect(ctx); err != nil {
		return captureDoc{}, err
	}
	subscribed := time.NewTimer(t.Timeout)
	defer subscribed.Stop()
	select {
	case err := <-ready:
		// A failed pushall request only delays the full report: keep going.
		if err != nil && !errors.Is(err, mqtt.ErrPushAll) {
			client.Close()
			return captureDoc{}, err
		}
	case <-subscribed.C:
		client.Close()
		return captureDoc{}, fmt.Errorf("the report topic was not subscribed within %s", t.Timeout)
	case <-ctx.Done():
		client.Close()
		return captureDoc{}, ctx.Err()
	}
	mu.Lock()
	started = time.Now()
	mu.Unlock()
	if err := publishWithin(ctx, client, []byte(getVersion), t.Timeout); err != nil {
		client.Close()
		return captureDoc{}, err
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	waitUntil := started.Add(wait)
	var end time.Time
	for {
		now := time.Now()
		select {
		case err := <-lost:
			client.Close()
			return captureDoc{}, fmt.Errorf("the connection to the printer was lost, so nothing was written: %w", err)
		default:
		}
		mu.Lock()
		gotFull := full
		mu.Unlock()
		if end.IsZero() && (gotFull || !now.Before(waitUntil)) {
			end = now.Add(seconds)
		}
		if !end.IsZero() && !now.Before(end) {
			break
		}
		select {
		case <-ctx.Done():
			client.Close()
			return captureDoc{}, ctx.Err()
		case err := <-lost:
			client.Close()
			return captureDoc{}, fmt.Errorf("the connection to the printer was lost, so nothing was written: %w", err)
		case <-ticker.C:
		}
	}
	client.Close()

	mu.Lock()
	defer mu.Unlock()
	doc := captureDoc{
		Format: captureFormat, Version: 1,
		ScriptVersion: "bambu-spike " + version.Version,
		CapturedAt:    time.Now().UTC().Format("2006-01-02T15:04:05Z"),
		Seconds:       seconds.Seconds(),
		Deltas:        []delta{},
	}
	for _, m := range msgs {
		switch {
		case doc.GetVersion == nil && isVersionReply(m.msg):
			doc.GetVersion = m.payload
		case doc.Pushall == nil && isFullReport(m.msg):
			doc.Pushall = m.payload
		default:
			doc.Deltas = append(doc.Deltas, delta{T: math.Round(m.at.Seconds()*1000) / 1000, Message: m.payload})
		}
	}
	return doc, nil
}

// recordCapture is record; a test replaces it to place a Ctrl-C exactly.
var recordCapture = record

func runCapture(ctx context.Context, args []string, _, stderr io.Writer) int {
	fs := flag.NewFlagSet("bambu-spike capture", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := addCommon(fs)
	seconds := fs.Int("seconds", defaultCaptureSeconds, "how long to record after the full report (at most 1800)")
	out := fs.String("out", "", "where to write the redacted capture (required)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 || *out == "" || *seconds < 1 || *seconds > maxCaptureSeconds {
		fmt.Fprintln(stderr, "bambu-spike capture: --out is required, --seconds is 1 to 1800, and nothing else may follow")
		return 2
	}
	t, err := o.target()
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike capture: %v\n", err)
		return 2
	}

	if _, ok := findPrinter(ctx, o, &t, "bambu-spike capture", stderr); !ok {
		return 1
	}

	fmt.Fprintf(stderr, "recording printer %s for %d s after its full report…\n", t.Serial, *seconds)
	doc, err := recordCapture(ctx, t, time.Duration(*seconds)*time.Second, connectWait)
	// record can return a finished recording when Ctrl-C lands in its last
	// tick: that is still an interrupt, and nothing is written.
	if ctx.Err() != nil {
		fmt.Fprintln(stderr, "bambu-spike capture: interrupted: nothing was written")
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike capture: %v\n", err)
		return 1
	}
	raw, err := json.Marshal(doc)
	if err == nil {
		raw, err = redactDocument(raw, t.Serial, []string{t.Host}, t.AccessCode)
	}
	var pretty bytes.Buffer
	if err == nil {
		err = json.Indent(&pretty, raw, "", "  ")
	}
	if err == nil {
		pretty.WriteByte('\n')
		err = writePrivate(*out, pretty.Bytes())
	}
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike capture: %v\n", err)
		return 1
	}
	fmt.Fprintf(stderr, "wrote %s\n", *out)
	if doc.Pushall == nil {
		fmt.Fprintln(stderr, "the printer sent no full AMS report; the file holds only what it did send")
	}
	fmt.Fprintln(stderr, "The serial, IP addresses, access code, RFID tag ids and job names are replaced by placeholders.")
	return 0
}
