package bambu

import (
	"testing"
)

func slot(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestMappingEntriesBecomeFlatSlots(t *testing.T) {
	for _, c := range []struct {
		in   any
		want any
	}{
		{float64(2), 2},           // unit 0 tray 2
		{float64(1<<8 | 3), 7},    // unit 1 tray 3
		{float64(128<<8 | 0), 16}, // the first AMS HT
		{float64(254 << 8), 254},  // the external spool
		{float64(255 << 8), 255},
		{float64(0xFFFF), nil}, // unused
		{float64(-1), nil},
		{float64(4<<8 | 0), nil}, // no fifth 4-slot unit
		{"3", 3},
		{nil, nil},
	} {
		if got := slot(mappingSlot(c.in)); got != c.want {
			t.Errorf("mappingSlot(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestLegacyMappingAndTrayNow(t *testing.T) {
	for _, c := range []struct {
		in        any
		ams, tray any
	}{
		{float64(2), 2, 2},
		{float64(516), 17, 17}, // an AMS HT started from the screen: unit 129 * 4
		{float64(254), 254, 254},
		{float64(255), 255, nil}, // tray_now 255 is no tray
		{float64(24), nil, nil},
		{float64(-1), nil, nil},
	} {
		if got := slot(amsMappingSlot(c.in)); got != c.ams {
			t.Errorf("amsMappingSlot(%v) = %v, want %v", c.in, got, c.ams)
		}
		if got := slot(trayNowSlot(c.in)); got != c.tray {
			t.Errorf("trayNowSlot(%v) = %v, want %v", c.in, got, c.tray)
		}
	}
}

func TestPythonConversions(t *testing.T) {
	for _, c := range []struct {
		in   any
		want any
	}{
		{float64(3.9), 3}, {" 12 ", 12}, {"+5", 5}, {true, 1}, {"1.5", nil}, {"", nil}, {nil, nil},
	} {
		n, ok := pyInt(c.in)
		var got any
		if ok {
			got = n
		}
		if got != c.want {
			t.Errorf("pyInt(%#v) = %v, want %v", c.in, got, c.want)
		}
	}
	for in, want := range map[string]int{"b": 11, "0x1F": 31, "f": 15} {
		if n, ok := hexInt(in); !ok || n != want {
			t.Errorf("hexInt(%q) = %d, %v", in, n, ok)
		}
	}
	for in, want := range map[any]string{nil: "", float64(0): "", float64(42): "42", 1.5: "1.5", "x": "x", true: "True"} {
		if got := pyStr(in); got != want {
			t.Errorf("pyStr(%#v) = %q, want %q", in, got, want)
		}
	}
	if p := intPtr("7"); p == nil || *p != 7 || intPtr("x") != nil {
		t.Error("intPtr")
	}
	if strip(" PLA ") != "PLA" || strip(nil) != "" || itoa(16) != "16" {
		t.Error("strip, itoa")
	}
	if nonzero("0000") || nonzero(nil) || !nonzero("00A1") {
		t.Error("nonzero: only zeros and spaces are nothing")
	}
	if truthy("") || truthy(float64(0)) || truthy(nil) || !truthy("GFA00") || !truthy([]any{1}) {
		t.Error("truthy")
	}
	if f, ok := pyFloat("0.035"); !ok || f != 0.035 {
		t.Error("pyFloat of a string")
	}
	if _, ok := pyFloat(nil); ok {
		t.Error("pyFloat of nothing")
	}
	if !sameJSON(map[string]any{"a": float64(1)}, map[string]any{"a": float64(1)}) || sameJSON("1", float64(1)) {
		t.Error("sameJSON: \"1\" is not 1, as in Python")
	}
}

func TestModelsFromVersion(t *testing.T) {
	got := modelsFromVersion(map[string]any{"module": []any{
		map[string]any{"name": "ota"}, map[string]any{"name": "n3f/0"}, map[string]any{"name": "n3s/128"},
		map[string]any{"name": "ams_f1/1"}, map[string]any{"name": "n3f/x"}, "junk",
	}})
	want := map[int]string{0: "AMS 2 Pro", 128: "AMS HT", 1: "AMS Lite"}
	if len(got) != len(want) {
		t.Fatalf("models = %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("unit %d = %q, want %q", k, got[k], v)
		}
	}
}

func TestDecodeMappingPrefersPrintMapping(t *testing.T) {
	both := map[string]any{"mapping": []any{float64(2), float64(0xFFFF)}, "ams_mapping": []any{float64(5)}}
	if got := decodeMapping(both); len(got) != 2 || *got[0] != 2 || got[1] != nil {
		t.Fatalf("decodeMapping = %v", got)
	}
	legacy := map[string]any{"mapping": []any{}, "ams_mapping": []any{float64(516), float64(-1)}}
	if got := decodeMapping(legacy); len(got) != 2 || *got[0] != 17 || got[1] != nil {
		t.Fatalf("legacy = %v", got)
	}
	if decodeMapping(map[string]any{}) != nil {
		t.Fatal("no mapping is nil, not empty")
	}
}
