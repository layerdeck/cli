package bambu

import (
	"regexp"
	"strings"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// Slots, as Python 1.6.13 numbers them (layerdeck_ams.py, "slots" and
// "print lifecycle"): four flat slots per AMS unit 0-3, then one per AMS HT
// (units 128-135) from 16, and the external holders keep Bambu's ids.
const (
	slotsPerUnit = 4
	maxUnits     = 4
	htUnitBase   = 128
	htUnits      = 8
	htSlotBase   = 16
	// noTray is ams.tray_now for "nothing loaded".
	noTray = 255
	// unusedFilament is a print.mapping entry for a filament the plate
	// does not use.
	unusedFilament = 0xFFFF
	// DefaultAMSModel names a unit the printer does not name.
	DefaultAMSModel = "AMS 2 Pro"
)

// isExternal is an external spool holder: vt_tray (254) on single-nozzle
// printers, vir_slot 254 and 255 on newer firmware.
func isExternal(slot int) bool { return slot == 254 || slot == 255 }

// moduleModels maps get_version module name prefixes to AMS models, as
// ha-bambulab reads them.
var moduleModels = map[string]string{"ams": "AMS", "ams_f1": "AMS Lite", "n3f": "AMS 2 Pro", "n3s": "AMS HT"}

// flatSlot is the slot Layerdeck stores for an AMS unit and tray.
func flatSlot(unit, tray int) (int, bool) {
	if htUnitBase <= unit && unit < htUnitBase+htUnits && tray == 0 {
		return htSlotBase + unit - htUnitBase, true
	}
	if 0 <= unit && unit < maxUnits && 0 <= tray && tray < slotsPerUnit {
		return unit*slotsPerUnit + tray, true
	}
	return 0, false
}

// modelsFromVersion maps unit id to model from a get_version reply's
// module names ("n3f/0" is an AMS 2 Pro, unit 0).
func modelsFromVersion(info map[string]any) map[int]string {
	out := map[int]string{}
	modules, _ := info["module"].([]any)
	for _, m := range modules {
		module, ok := m.(map[string]any)
		if !ok {
			continue
		}
		prefix, index, _ := strings.Cut(pyStr(module["name"]), "/")
		model, known := moduleModels[prefix]
		if !known || index == "" || strings.Trim(index, "0123456789") != "" {
			continue
		}
		if n, ok := pyInt(index); ok {
			out[n] = model
		}
	}
	return out
}

// mappingSlot reads one print.mapping entry (newer firmware): unit << 8 |
// tray, the external holders as units 254 and 255.
func mappingSlot(v any) *int {
	n, ok := pyInt(v)
	if !ok {
		return nil
	}
	return mappingSlotOf(n)
}

// mappingSlotOf is mappingSlot of a number already read.
func mappingSlotOf(n int) *int {
	if n < 0 || n == unusedFilament {
		return nil
	}
	if isExternal(n >> 8) {
		s := n >> 8
		return &s
	}
	if s, ok := flatSlot(n>>8, n&0xFF); ok {
		return &s
	}
	return nil
}

// amsMappingSlot reads one ams_mapping entry (older firmware): a flat
// index already, an AMS HT started from the screen as unit * 4.
func amsMappingSlot(v any) *int {
	n, ok := pyInt(v)
	if !ok || n < 0 {
		return nil
	}
	if isExternal(n) {
		return &n
	}
	unit, tray := n/slotsPerUnit, n%slotsPerUnit
	if tray == 0 && htUnitBase <= unit && unit < htUnitBase+htUnits {
		s := htSlotBase + unit - htUnitBase
		return &s
	}
	if 0 <= n && n < htSlotBase+htUnits {
		return &n
	}
	return nil
}

// trayNowSlot reads ams.tray_now: a flat index like ams_mapping, 254 the
// external spool, 255 none.
func trayNowSlot(v any) *int {
	n, ok := pyInt(v)
	if !ok || n == noTray {
		return nil
	}
	return amsMappingSlot(v)
}

// decodeMapping is each filament's flat slot, from print.mapping when the
// firmware sends it, else ams_mapping; nil when it sent neither.
func decodeMapping(job map[string]any) []*int {
	if mapping, ok := job["mapping"].([]any); ok && len(mapping) > 0 {
		out := make([]*int, len(mapping))
		for i, v := range mapping {
			out[i] = mappingSlot(v)
		}
		return out
	}
	if legacy, ok := job["ams_mapping"].([]any); ok && len(legacy) > 0 {
		out := make([]*int, len(legacy))
		for i, v := range legacy {
			out[i] = amsMappingSlot(v)
		}
		return out
	}
	return nil
}

// firmwareShape is a firmware version as the server takes it
// ("01.03.00.00"): 1-32 digits and dots.
var firmwareShape = regexp.MustCompile(`^[0-9.]{1,32}$`)

// firmwareFromVersion is the printer's own firmware from a get_version
// reply: the first module named "ota", its sw_ver stripped, when it has the
// shape; else "". It is Python 1.6.14's firmware_from_version.
func firmwareFromVersion(info map[string]any) string {
	modules, _ := info["module"].([]any)
	for _, m := range modules {
		module, ok := m.(map[string]any)
		if !ok || module["name"] != "ota" {
			continue
		}
		v, _ := module["sw_ver"].(string)
		if v = pyfmt.Strip(v); firmwareShape.MatchString(v) {
			return v
		}
		return ""
	}
	return ""
}
