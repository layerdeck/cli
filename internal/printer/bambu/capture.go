package bambu

import (
	"bytes"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

// A capture is what a printer sent over a while, recorded to share
// (Python 1.6.13's record and capture_to): the get_version reply, the
// first full report, and every other report as a change at its time,
// redacted before it is written.

// CaptureFormat names a capture file (Python's CAPTURE_FORMAT).
const CaptureFormat = "layerdeck-ams-capture"

// CaptureDelta is one report after the start, t seconds in.
type CaptureDelta struct {
	T       float64         `json:"t"`
	Message json.RawMessage `json:"message"`
}

// Capture is a capture file, in Python's field order.
type Capture struct {
	Format        string          `json:"format"`
	Version       int             `json:"version"`
	ScriptVersion string          `json:"script_version"`
	CapturedAt    string          `json:"captured_at"`
	Seconds       float64         `json:"seconds"`
	Pushall       json.RawMessage `json:"pushall"`
	GetVersion    json.RawMessage `json:"get_version"`
	Deltas        []CaptureDelta  `json:"deltas"`
}

// TimedReport is a report and when it came after the recording started.
type TimedReport struct {
	After time.Duration
	Raw   []byte
	Msg   map[string]any
}

// IsVersionReply is the printer's answer to get_version.
func IsVersionReply(msg map[string]any) bool {
	info, _ := msg["info"].(map[string]any)
	return info["command"] == "get_version"
}

// IsFullReport is a full AMS report, as pushall's answer is (Python's
// is_full_report).
func IsFullReport(msg map[string]any) bool {
	pr, _ := msg["print"].(map[string]any)
	ams, ok := pr["ams"].(map[string]any)
	if !ok {
		return false
	}
	units, ok := ams["ams"].([]any)
	return ok && isFull(units, ams)
}

// NewCapture sorts reports as Python's record does: the first get_version
// reply and the first full report apart, every other report a change at
// its time, in milliseconds. script names the program that recorded it.
func NewCapture(script string, seconds time.Duration, at time.Time, reports []TimedReport) Capture {
	c := Capture{
		Format: CaptureFormat, Version: 1, ScriptVersion: script,
		CapturedAt: at.UTC().Format("2006-01-02T15:04:05Z"), Seconds: seconds.Seconds(), Deltas: []CaptureDelta{},
	}
	for _, r := range reports {
		switch {
		case c.GetVersion == nil && IsVersionReply(r.Msg):
			c.GetVersion = r.Raw
		case c.Pushall == nil && IsFullReport(r.Msg):
			c.Pushall = r.Raw
		default:
			c.Deltas = append(c.Deltas, CaptureDelta{T: math.Round(r.After.Seconds()*1000) / 1000, Message: r.Raw})
		}
	}
	return c
}

// WriteCapture redacts c and writes it to path, indented, atomically and
// readable by its owner only.
func WriteCapture(path string, c Capture, x Redaction) error {
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if raw, err = x.Apply(raw); err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, raw, "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	return fsx.WriteAtomicShared(path, pretty.Bytes())
}

// IsCapture says whether doc is a capture.
func IsCapture(doc map[string]any) bool { return doc != nil && doc["format"] == CaptureFormat }

// CapturedMessage is one report of a capture and when it came, after the
// start of the recording.
type CapturedMessage struct {
	After time.Duration
	Msg   map[string]any
}

// CaptureMessages is a capture's reports in the order they are replayed
// (Python's apply_capture and replay_loads): the get_version reply and the
// full report at the start, then every change at its time. Anything that
// is not a report is skipped.
func CaptureMessages(doc map[string]any) []CapturedMessage {
	var out []CapturedMessage
	for _, key := range []string{"get_version", "pushall"} {
		if msg, ok := doc[key].(map[string]any); ok {
			out = append(out, CapturedMessage{Msg: msg})
		}
	}
	deltas, _ := doc["deltas"].([]any)
	for _, d := range deltas {
		delta, ok := d.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := delta["message"].(map[string]any)
		if !ok {
			continue
		}
		out = append(out, CapturedMessage{After: seconds(delta["t"]), Msg: msg})
	}
	return out
}

// seconds is Python's float(t or 0) as a duration; a value float() would
// refuse is 0.
func seconds(v any) time.Duration {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case string:
		f, _ = strconv.ParseFloat(strings.TrimSpace(x), 64)
	case bool:
		if x {
			f = 1
		}
	}
	return time.Duration(f * float64(time.Second))
}
