package bambu

import (
	"fmt"
	"math"
	"reflect"
	"strings"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// Writing a chosen spool's filament to a tray (layerdeck ams --push), as
// Python 1.6.13's pushes_for, tray_setting and k_setting do. Only while the
// printer is idle, only for a slot whose spool a person chose, never to a
// tray with an RFID tag (the tag is the printer's own truth), never to an
// external holder, and never a colour the server did not give.

// pushAssigners are the assigned_by values of a person's choice (Python's
// PUSH_ASSIGNERS): only those are written to the printer.
var pushAssigners = map[string]bool{"user": true, "tag": true}

// Push is one command for a tray.
type Push struct {
	Slot    int
	Command map[string]any
}

// Pushes is what to write after a sync, from the slots the server
// answered (each with slot_index, assigned_by and push). pushK adds the
// tuned pressure advance, which is experimental.
func (s *State) Pushes(slots []map[string]any, pushK bool) []Push {
	if s.gcodeState != "" && !idleStates[strings.ToUpper(s.gcodeState)] {
		return nil
	}
	var out []Push
	for _, slot := range slots {
		push, _ := slot["push"].(map[string]any)
		by, _ := slot["assigned_by"].(string)
		if len(push) == 0 || !pushAssigners[by] {
			continue
		}
		index, ok := pyInt(slot["slot_index"])
		if !ok || isExternal(index) {
			continue // writing an external holder is not supported yet
		}
		tray := s.rawTray(index)
		if nonzero(tray["tray_uuid"]) {
			continue
		}
		if cmd := traySetting(index, push, tray); cmd != nil {
			out = append(out, Push{Slot: index, Command: cmd})
		}
		if k, ok := pyFloat(push["k_value"]); pushK && push["k_value"] != nil && ok {
			if cmd := kSetting(index, k, tray); cmd != nil {
				out = append(out, Push{Slot: index, Command: cmd})
			}
		}
	}
	return out
}

// rawTray is a slot's tray as the printer reported it; empty when unknown.
func (s *State) rawTray(slot int) map[string]any {
	var tray map[string]any
	if isExternal(slot) {
		tray = s.external[slot]
	} else {
		unit, t := unitAndTray(slot)
		tray = s.trays[unitTray{unit, t}]
	}
	if tray == nil {
		return map[string]any{}
	}
	return tray
}

// firstTruthy is Python's a or b or ...: the first value that is true, else
// the last.
func firstTruthy(vals ...any) any {
	for _, v := range vals {
		if truthy(v) {
			return v
		}
	}
	return vals[len(vals)-1]
}

// pyEqual is Python's == for two decoded JSON values: numbers (and bools)
// by value, the rest as JSON.
func pyEqual(a, b any) bool {
	fa, okA := number(a)
	fb, okB := number(b)
	if okA && okB {
		return fa == fb
	}
	return reflect.DeepEqual(a, b)
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// orZero is Python's _int(value, 0).
func orZero(v any) int {
	n, _ := pyInt(v)
	return n
}

// traySetting is the ams_filament_setting command that makes the tray
// match push, or nil when it already does or nothing safe can be sent.
// Unknown values keep what the tray has: a colour is never invented, and
// temperatures are sent only as a pair.
func traySetting(slot int, push, tray map[string]any) map[string]any {
	unit, trayID := unitAndTray(slot)
	colour := pyStr(tray["tray_color"])
	if hex, ok := push["colour_hex"].(string); ok && hex != "" {
		colour = strings.ToUpper(strings.TrimLeft(hex, "#")) + "FF"
	}
	tmin, tmax := push["nozzle_temp_min"], push["nozzle_temp_max"]
	if tmin == nil || tmax == nil {
		tmin, tmax = orZero(tray["nozzle_temp_min"]), orZero(tray["nozzle_temp_max"])
	}
	keys := []string{"tray_type", "tray_info_idx", "tray_color", "nozzle_temp_min", "nozzle_temp_max"}
	want := []any{
		firstTruthy(push["material"], tray["tray_type"], ""),
		firstTruthy(push["filament_id"], tray["tray_info_idx"], ""),
		colour, tmin, tmax,
	}
	have := []any{
		firstTruthy(tray["tray_type"], ""),
		firstTruthy(tray["tray_info_idx"], ""),
		strings.ToUpper(pyStr(tray["tray_color"])),
		orZero(tray["nozzle_temp_min"]), orZero(tray["nozzle_temp_max"]),
	}
	same := true
	for i := range want {
		same = same && pyEqual(want[i], have[i])
	}
	if !truthy(want[0]) || colour == "" || same {
		return nil
	}
	cmd := map[string]any{
		"command": "ams_filament_setting", "ams_id": unit, "tray_id": trayID, "slot_id": trayID, "setting_id": "",
	}
	for i, k := range keys {
		cmd[k] = want[i]
	}
	return map[string]any{"print": cmd}
}

// kSetting is the experimental extrusion_cali_set command, the legacy form
// Bambu Studio sends with the global tray index; nil when the tray already
// has k, or k is out of range.
func kSetting(slot int, k float64, tray map[string]any) map[string]any {
	if !(k > 0 && k <= maxK) {
		return nil
	}
	if current, ok := pyFloat(tray["k"]); tray["k"] != nil && ok && math.Abs(current-k) < 0.0005 {
		return nil
	}
	unit, trayID := unitAndTray(slot)
	global := unit
	if unit < htUnitBase {
		global = unit*slotsPerUnit + trayID
	}
	return map[string]any{"print": map[string]any{
		"command": "extrusion_cali_set", "tray_id": global, "k_value": pyfmt.Round(k, 4), "n_coef": 1.4,
	}}
}

// Refusal is the sentence for a printer's reply that refused a tray write
// (Python's report_refusals); "" for any other message.
func Refusal(msg map[string]any) string {
	pr, _ := msg["print"].(map[string]any)
	command, _ := pr["command"].(string)
	if command != "ams_filament_setting" && command != "extrusion_cali_set" {
		return ""
	}
	result, given := pr["result"]
	if !given {
		result = ""
	}
	if r := strings.ToLower(pyRepr(result)); r == "" || r == "success" {
		return ""
	}
	why := pr["reason"]
	if !truthy(why) {
		why = result
	}
	return fmt.Sprintf("the printer refused %s (%s); writing from a third-party tool may need LAN-only mode with Developer Mode on", //tui-text:allow layerdeck_ams.py's words, compared byte for byte by the parity goldens
		command, pyRepr(why))
}

// pyRepr is Python's str(value) for decoded JSON.
func pyRepr(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		if x == 0 {
			return "0"
		}
	case string:
		return x
	}
	return pyStr(v)
}
