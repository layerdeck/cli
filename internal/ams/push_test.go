package ams

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// commands collects the tray writes the printer is sent, until stop; reply,
// when set, is reported back after each.
func (w *world) commands(reply []byte) (stop func() []map[string]any) {
	w.t.Helper()
	done := make(chan struct{})
	out := make(chan []map[string]any, 1)
	go func() {
		var got []map[string]any
		for {
			select {
			case <-done:
				out <- got
				return
			case raw := <-w.printer.Requests():
				var msg map[string]map[string]any
				if json.Unmarshal(raw, &msg) != nil || msg["print"] == nil {
					continue
				}
				got = append(got, msg["print"])
				if reply != nil {
					w.printer.Report(reply)
				}
			}
		}
	}()
	return func() []map[string]any {
		close(done)
		return <-out
	}
}

var orange = map[string]any{"colour_hex": "#ff8800", "material": "PLA", "filament_id": "GFA00",
	"nozzle_temp_min": 190, "nozzle_temp_max": 230, "k_value": 0.025}

func TestPushWritesTheChosenSpoolToItsTray(t *testing.T) {
	w := newWorld(t)
	w.api.answerSlots(
		map[string]any{"slot_index": 1, "status": "assigned", "assigned_by": "user", "push": orange},
		map[string]any{"slot_index": 3, "status": "auto_assigned", "assigned_by": "auto", "push": orange},
	)
	stop := w.commands(nil)
	code, out, errOut := w.run("", "--push")
	got := stop()
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if len(got) != 1 || got[0]["command"] != "ams_filament_setting" || got[0]["tray_id"] != 1.0 ||
		got[0]["tray_color"] != "FF8800FF" || got[0]["sequence_id"] == nil {
		t.Errorf("commands %v", got)
	}
	if !strings.Contains(errOut, w.printer.Serial+": setting tray 2: {") {
		t.Errorf("the write is not said: %s", errOut)
	}
	w.noSecret(out, errOut)

	// --push-k also sets the tuned K.
	stop = w.commands(nil)
	if code, _, errOut := w.run("", "--push-k"); code != 0 {
		t.Fatalf("--push-k: exit %d: %s", code, errOut)
	}
	if got := stop(); len(got) != 2 || got[1]["command"] != "extrusion_cali_set" || got[1]["k_value"] != 0.025 {
		t.Errorf("--push-k commands %v", got)
	}
}

func TestARefusedWriteIsSaidWithItsCause(t *testing.T) {
	w := newWorld(t)
	w.replies = 3 * time.Second
	w.api.answerSlots(map[string]any{"slot_index": 1, "status": "assigned", "assigned_by": "user", "push": orange})
	stop := w.commands([]byte(`{"print":{"command":"ams_filament_setting","result":"fail","reason":"forbidden"}}`))
	code, _, errOut := w.run("", "--push")
	stop()
	want := w.printer.Serial + ": the printer refused ams_filament_setting (forbidden); writing from a third-party tool " +
		"may need LAN-only mode with Developer Mode on"
	if code != 0 || !strings.Contains(errOut, want) {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
}

// Nothing is written while the printer prints, nor without --push.
func TestNothingIsWrittenWhilePrintingOrWithoutPush(t *testing.T) {
	w := newWorld(t)
	w.api.answerSlots(map[string]any{"slot_index": 1, "status": "assigned", "assigned_by": "user", "push": orange})
	stop := w.commands(nil)
	if code, _, errOut := w.run(""); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var full map[string]any
	_ = json.Unmarshal(pushall(t), &full)
	full["print"].(map[string]any)["gcode_state"] = "RUNNING"
	busy, _ := json.Marshal(full)
	w.printer.SetSnapshot(busy)
	if code, _, errOut := w.run("", "--push"); code != 0 {
		t.Fatalf("printing: exit %d: %s", code, errOut)
	}
	if got := stop(); len(got) != 0 {
		t.Errorf("commands %v", got)
	}
}

// The printer changes while a person answers --ask: a print starts, or a
// spool with an RFID tag is loaded in the tray. The push sees it, and
// writes nothing.
func TestAChangeDuringTheQuestionStopsThePush(t *testing.T) {
	for name, c := range map[string]struct {
		delta  string
		change func(pr map[string]any)
	}{
		"a print starts": {`{"print":{"gcode_state":"RUNNING"}}`, func(pr map[string]any) { pr["gcode_state"] = "RUNNING" }},
		"an RFID spool is loaded": {
			`{"print":{"ams":{"ams":[{"id":"0","tray":[{"id":"1","tray_uuid":"0F1E2D3C4B5A69788796A5B4C3D2E1F0"}]}]}}}`,
			func(pr map[string]any) {
				tray := pr["ams"].(map[string]any)["ams"].([]any)[0].(map[string]any)["tray"].([]any)[1].(map[string]any)
				tray["tray_uuid"] = "0F1E2D3C4B5A69788796A5B4C3D2E1F0"
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.api.answerSlots(map[string]any{"slot_index": 1, "status": "assigned", "assigned_by": "user", "push": orange}, unknownSlot)
			w.tty, w.stdin = true, "\n"
			w.onRead = func() {
				var full map[string]any
				_ = json.Unmarshal(pushall(t), &full)
				c.change(full["print"].(map[string]any))
				now, _ := json.Marshal(full)
				w.printer.SetSnapshot(now)
				w.printer.Report([]byte(c.delta))
			}
			stop := w.commands(nil)
			code, _, errOut := w.run("", "--ask", "--push")
			got := stop()
			if code != 0 {
				t.Fatalf("exit %d: %s", code, errOut)
			}
			if len(got) != 0 {
				t.Errorf("commands %v", got)
			}
		})
	}
}
