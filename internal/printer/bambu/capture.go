package bambu

import (
	"strconv"
	"strings"
	"time"
)

// CaptureFormat names a capture file: what a printer sent over a while, as
// `layerdeck ams --capture` records it (Python 1.6.13's CAPTURE_FORMAT).
const CaptureFormat = "layerdeck-ams-capture"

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
