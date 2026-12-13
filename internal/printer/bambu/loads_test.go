package bambu

import (
	"encoding/json"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// The load detector's cases are Python 1.6.13's (material
// script/test_layerdeck_ams_loads.py), at the driver's end: which loads
// finished, and whether a job holds the printer. The settle time, in which
// a starting job claims a load, is the watcher's (its tests, and
// TestBridgeGolden).

// t0 is the tests' first report time; each next report is 5 s later.
var t0 = time.Unix(1764000000, 0).UTC()

// idleFull is Python's pushall(tray_now): the full-report fixture, idle,
// with tray_now feeding (255: none) and the AMS loaded or idle.
func idleFull(t *testing.T, trayNow int) map[string]any {
	t.Helper()
	var msg map[string]any
	if err := json.Unmarshal(pushall(t), &msg); err != nil {
		t.Fatal(err)
	}
	pr := msg["print"].(map[string]any)
	pr["gcode_state"] = "IDLE"
	pr["ams"].(map[string]any)["tray_now"] = strconv.Itoa(trayNow)
	pr["ams_status"] = float64(0)
	if trayNow != 255 {
		pr["ams_status"] = float64(0x0300)
	}
	pr["stg_cur"] = float64(255)
	return msg
}

// delta is one push_status change report; tray_now goes under ams, as the
// printer sends it.
func delta(fields map[string]any) map[string]any {
	pr := map[string]any{"command": "push_status"}
	for k, v := range fields {
		if k == "tray_now" {
			pr["ams"] = map[string]any{"tray_now": strconv.Itoa(v.(int))}
			continue
		}
		if n, ok := v.(int); ok {
			v = float64(n)
		}
		pr[k] = v
	}
	return map[string]any{"print": pr}
}

type f = map[string]any

// loadFromScreen is Python's load(slot, prev): the AMS goes into a filament
// change, stg_cur says "filament loading", tray_now becomes the tray, and
// all goes idle.
func loadFromScreen(slot, prev int) []map[string]any {
	return []map[string]any{
		delta(f{"ams_status": 0x0102, "stg_cur": 24}),
		delta(f{"ams_status": 0x0105, "tray_now": prev}),
		delta(f{"ams_status": 0x0107, "tray_now": slot}),
		delta(f{"ams_status": 0x0300, "stg_cur": 255}),
	}
}

func unloadFromScreen() []map[string]any {
	return []map[string]any{
		delta(f{"ams_status": 0x0103, "stg_cur": 22}),
		delta(f{"ams_status": 0x0104, "tray_now": 255}),
		delta(f{"ams_status": 0x0000, "stg_cur": 255}),
	}
}

// follow merges each report into state and the detector, 5 s apart from
// start, and returns every load finished and the last report.
func follow(d *LoadDetector, state *State, start time.Time, reports ...[]map[string]any) ([]driver.Load, driver.LoadReport) {
	var loads []driver.Load
	var last driver.LoadReport
	now := start
	for _, list := range reports {
		for _, msg := range list {
			state.Apply(msg)
			d.Observe(msg, state, now)
			last = d.Report(state)
			loads = append(loads, last.Finished...)
			now = now.Add(5 * time.Second)
		}
	}
	return loads, last
}

func one(msg map[string]any) []map[string]any { return []map[string]any{msg} }

func slotsOf(loads []driver.Load) []int {
	out := []int{}
	for _, l := range loads {
		out = append(out, l.Slot)
	}
	return out
}

func TestTrayNowFeedsExtruderZero(t *testing.T) {
	for _, c := range []struct {
		pr   map[string]any
		want map[int]*int
	}{
		{f{"ams": f{"tray_now": "5"}}, map[int]*int{0: ptr(5)}},
		{f{"ams": f{"tray_now": "255"}}, map[int]*int{0: nil}},
		{f{"ams": f{"tray_now": "254"}}, map[int]*int{0: ptr(254)}},
		{f{"ams": f{}}, map[int]*int{}},
	} {
		if got := feedsMap(feedingSlots(c.pr)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("feedingSlots(%v) = %v, want %v", c.pr, got, c.want)
		}
	}
}

func TestExtruderSnowWinsOnDualNozzleFirmware(t *testing.T) {
	pr := f{
		"ams":    f{"tray_now": "3"},
		"device": f{"extruder": f{"info": []any{f{"id": float64(0), "snow": float64(0x0103)}, f{"id": float64(1), "snow": float64(0xFFFF)}}}},
	}
	if got := feedsMap(feedingSlots(pr)); !reflect.DeepEqual(got, map[int]*int{0: ptr(7), 1: nil}) {
		t.Fatalf("feeds = %v", got)
	}
	for v, want := range map[float64]*int{0x00FF: nil, 254 << 8: ptr(254), 0x8000: ptr(16), 0xFFFF: nil, -1: nil} {
		if got := snowSlot(v); !reflect.DeepEqual(got, want) {
			t.Errorf("snowSlot(%#x) = %v, want %v", int(v), deref(got), deref(want))
		}
	}
	if snowSlot("x") != nil {
		t.Error("a snow that is not a number is no slot")
	}
}

func ptr(n int) *int { return &n }

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func feedsMap(feeds []feed) map[int]*int {
	out := map[int]*int{}
	for _, fd := range feeds {
		out[fd.extruder] = fd.slot
	}
	return out
}

func TestAnIdleLoadCountsOnce(t *testing.T) {
	loads, last := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(1, 255))
	if len(loads) != 1 || last.InJob {
		t.Fatalf("loads = %+v, in job %v", loads, last.InJob)
	}
	l := loads[0]
	if l.Slot != 1 || l.Extruder != 0 || l.PreviousSlot != nil || l.Unit == nil || *l.Unit != 0 {
		t.Fatalf("load = %+v", l)
	}
	// The tray changed with the third report of the load (the fourth report).
	if !l.At.Equal(t0.Add(15 * time.Second)) {
		t.Fatalf("at = %v", l.At)
	}
	if l.Filament.Material != "PETG" || l.Filament.ColourHex != "00AE42FF" || l.Filament.FilamentID != "GFG99" {
		t.Fatalf("filament = %+v", l.Filament)
	}
}

func TestASwapNamesTheTrayItReplaced(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(0, 255), unloadFromScreen(), loadFromScreen(1, 255))
	if got := slotsOf(loads); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Fatalf("slots = %v", got)
	}
	swap := []map[string]any{
		idleFull(t, 0), delta(f{"ams_status": 0x0103, "stg_cur": 4}), delta(f{"tray_now": 255}),
		delta(f{"ams_status": 0x0107, "tray_now": 1}), delta(f{"ams_status": 0x0300, "stg_cur": 255}),
	}
	loads, _ = follow(NewLoadDetector(), NewState(), t0, swap)
	if len(loads) != 1 || loads[0].Slot != 1 || loads[0].PreviousSlot == nil || *loads[0].PreviousSlot != 0 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestTheRFIDSpoolIsDescribed(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(0, 255))
	if len(loads) != 1 || loads[0].Filament.TrayUUID != "A1B2C3D4E5F60718293A4B5C6D7E8F90" || loads[0].Filament.TagUID != "1A2B3C4D5E6F7081" {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestTheExternalSpoolHasNoAMSUnit(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(254, 255))
	if len(loads) != 1 || loads[0].Slot != 254 || loads[0].Unit != nil || loads[0].Filament.Material != "TPU" {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestAnAMSHTLoadNamesItsUnit(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(16, 255))
	if len(loads) != 1 || loads[0].Slot != 16 || loads[0].Unit == nil || *loads[0].Unit != 128 || loads[0].Filament.Material != "PA-CF" {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestALoadDuringAPrintDoesNotCount(t *testing.T) {
	d, state := NewLoadDetector(), NewState()
	loads, last := follow(d, state, t0, one(idleFull(t, 255)),
		one(delta(f{"gcode_state": "RUNNING", "task_id": "7", "tray_now": 0})), loadFromScreen(1, 0))
	if len(loads) != 0 || !last.InJob {
		t.Fatalf("loads = %+v, in job %v", loads, last.InJob)
	}
	loads, last = follow(d, state, t0.Add(time.Minute), one(delta(f{"gcode_state": "FINISH"})))
	if len(loads) != 0 || last.InJob {
		t.Fatalf("after the job: loads = %+v, in job %v", loads, last.InJob)
	}
}

func TestAJobsOwnFirstLoadDoesNotCount(t *testing.T) {
	// PREPARE comes before the printer loads the job's filament.
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)),
		one(delta(f{"gcode_state": "PREPARE", "task_id": "7"})), loadFromScreen(2, 255))
	if len(loads) != 0 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestAJobStartingAfterTheLoadIsInJob(t *testing.T) {
	d, state := NewLoadDetector(), NewState()
	loads, _ := follow(d, state, t0, one(idleFull(t, 255)), loadFromScreen(1, 255))
	if len(loads) != 1 {
		t.Fatalf("loads = %+v", loads)
	}
	_, last := follow(d, state, t0.Add(time.Minute), one(delta(f{"gcode_state": "PREPARE", "task_id": "8"})))
	if len(last.Finished) != 0 || !last.InJob {
		t.Fatalf("report = %+v: the watcher needs InJob to leave the settling load to the job", last)
	}
}

func TestAnUnloadAloneIsNotALoad(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 0)), unloadFromScreen())
	if len(loads) != 0 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestTheEndOfPrintUnloadIsNotALoad(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)),
		one(delta(f{"gcode_state": "RUNNING", "task_id": "7", "tray_now": 0})), one(delta(f{"gcode_state": "FINISH"})), unloadFromScreen())
	if len(loads) != 0 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestRepeatedReportsCountOnce(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), loadFromScreen(1, 255),
		one(delta(f{"tray_now": 1})), one(delta(f{"ams_status": 0x0300, "tray_now": 1})), one(delta(f{"tray_now": 1})))
	if len(loads) != 1 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestASnapshotWithATrayLoadedIsABaseline(t *testing.T) {
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 1)), one(delta(f{"tray_now": 1})))
	if len(loads) != 0 {
		t.Fatalf("a bridge that restarts with a tray loaded reports nothing for it: %+v", loads)
	}
}

func TestARestartMidLoadReportsTheLoadOnce(t *testing.T) {
	load := loadFromScreen(1, 255)
	first, _ := follow(NewLoadDetector(), NewState(), t0, one(idleFull(t, 255)), load[:2])
	if len(first) != 0 {
		t.Fatalf("first = %+v", first)
	}
	// A new session: a new detector and state, as Connect makes them.
	mid := idleFull(t, 1)
	mid["print"].(map[string]any)["ams_status"] = float64(0x0107)
	mid["print"].(map[string]any)["stg_cur"] = float64(24)
	loads, _ := follow(NewLoadDetector(), NewState(), t0.Add(time.Minute), one(mid), one(delta(f{"ams_status": 0x0300, "stg_cur": 255})))
	if len(loads) != 1 || loads[0].Slot != 1 || loads[0].PreviousSlot != nil {
		t.Fatalf("loads = %+v", loads)
	}
	// A reconnect after the load finished sees a baseline: nothing more.
	again, _ := follow(NewLoadDetector(), NewState(), t0.Add(2*time.Minute), one(idleFull(t, 1)))
	if len(again) != 0 {
		t.Fatalf("again = %+v", again)
	}
}

func TestWithoutStageFieldsATrayChangeStillCounts(t *testing.T) {
	report := idleFull(t, 255)
	delete(report["print"].(map[string]any), "ams_status")
	delete(report["print"].(map[string]any), "stg_cur")
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(report), one(delta(f{"tray_now": 1})))
	if got := slotsOf(loads); !reflect.DeepEqual(got, []int{1}) {
		t.Fatalf("slots = %v", got)
	}
}

func TestASnowChangeIsALoadOfThatExtruder(t *testing.T) {
	report := idleFull(t, 255)
	report["print"].(map[string]any)["device"] = f{"extruder": f{"info": []any{
		f{"id": float64(0), "snow": float64(0x00FF)}, f{"id": float64(1), "snow": float64(0xFFFF)},
	}}}
	snow := func(id, v int) map[string]any {
		return map[string]any{"print": f{"device": f{"extruder": f{"info": []any{f{"id": float64(id), "snow": float64(v)}}}}, "ams": f{"tray_now": "3"}}}
	}
	loads, _ := follow(NewLoadDetector(), NewState(), t0, one(report), one(snow(1, 0x0001)), one(snow(0, 254<<8)))
	if len(loads) != 2 || loads[0].Extruder != 1 || loads[0].Slot != 1 || loads[1].Extruder != 0 || loads[1].Slot != 254 {
		t.Fatalf("loads = %+v", loads)
	}
}

func TestAReportGivesEachLoadOnce(t *testing.T) {
	d, state := NewLoadDetector(), NewState()
	for _, msg := range append([]map[string]any{idleFull(t, 255)}, loadFromScreen(1, 255)...) {
		state.Apply(msg)
		d.Observe(msg, state, t0)
	}
	if got := d.Report(state); len(got.Finished) != 1 {
		t.Fatalf("report = %+v", got)
	}
	if got := d.Report(state); len(got.Finished) != 0 {
		t.Fatalf("second report = %+v", got)
	}
}

// Python reads gcode_state as a string, and "" (none yet) is not idle.
func TestAPrinterThatHasNotSaidItIsIdleMayBeInAJob(t *testing.T) {
	d, state := NewLoadDetector(), NewState()
	if !d.Report(state).InJob {
		t.Fatal("no gcode_state yet: Python counts it as in a job")
	}
	for _, c := range []struct {
		state any
		want  bool
	}{{"idle", false}, {"FINISH", false}, {"FAILED", false}, {"SLICING", true}, {float64(1), true}} {
		state := NewState()
		state.Apply(delta(f{"gcode_state": c.state}))
		if got := d.Report(state).InJob; got != c.want {
			t.Errorf("gcode_state %v: in job %v, want %v", c.state, got, c.want)
		}
	}
	// A gcode_state that is not a string leaves the last one.
	state = NewState()
	state.Apply(delta(f{"gcode_state": "IDLE"}))
	state.Apply(delta(f{"gcode_state": float64(3)}))
	if d.Report(state).InJob {
		t.Fatal("a number replaced the string gcode_state")
	}
}

func version(modules ...any) map[string]any {
	return map[string]any{"info": map[string]any{"command": "get_version", "module": modules}}
}

func TestTheOTAModuleGivesTheFirmware(t *testing.T) {
	state := NewState()
	var msg map[string]any
	if err := json.Unmarshal(pushall(t), &msg); err != nil {
		t.Fatal(err)
	}
	state.Apply(msg)
	if state.Firmware() != "01.01.00.00" {
		t.Fatalf("firmware = %q", state.Firmware())
	}
	state = NewState()
	state.Apply(version(f{"name": "n3f/0", "sw_ver": "00.00.07.73"}, f{"name": "ota", "sw_ver": " 01.03.00.00 "}))
	if state.Firmware() != "01.03.00.00" || !state.HasModels() {
		t.Fatalf("firmware = %q, models %v", state.Firmware(), state.HasModels())
	}
}

func TestAMalformedOrMissingFirmwareIsNotTaken(t *testing.T) {
	long := ""
	for range 33 {
		long += "1"
	}
	for _, modules := range [][]any{
		{f{"name": "ota", "sw_ver": "01.03.00.00-beta"}},
		{f{"name": "ota", "sw_ver": long}},
		{f{"name": "ota", "sw_ver": ""}},
		{f{"name": "ota", "sw_ver": 1.3}},
		{f{"name": "ota/0", "sw_ver": "01.03.00.00"}},
		{f{"name": "n3f/0", "sw_ver": "00.00.07.73"}},
		{"ota"},
		// The first ota module decides, as in Python.
		{f{"name": "ota", "sw_ver": "x"}, f{"name": "ota", "sw_ver": "01.03.00.00"}},
	} {
		state := NewState()
		state.Apply(version(modules...))
		if state.Firmware() != "" {
			t.Errorf("%v: firmware = %q", modules, state.Firmware())
		}
	}
	state := NewState()
	state.Apply(map[string]any{"info": f{"command": "get_version", "module": "ota"}})
	if state.Firmware() != "" {
		t.Fatalf("firmware = %q", state.Firmware())
	}
	thirtyTwo := long[:32]
	state.Apply(version(f{"name": "ota", "sw_ver": thirtyTwo}))
	if state.Firmware() != thirtyTwo {
		t.Fatalf("32 digits: firmware = %q", state.Firmware())
	}
}

func TestABadVersionReplyKeepsTheFirmwareAlreadyKnown(t *testing.T) {
	state := NewState()
	state.Apply(version(f{"name": "ota", "sw_ver": "01.01.00.00"}))
	state.Apply(version(f{"name": "ota", "sw_ver": "garbage"}))
	if state.Firmware() != "01.01.00.00" {
		t.Fatalf("firmware = %q", state.Firmware())
	}
}
