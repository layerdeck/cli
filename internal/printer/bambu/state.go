package bambu

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// jobKeys are the push_status fields the job lifecycle reads (Python's
// JOB_KEYS).
var jobKeys = []string{
	"gcode_state", "task_id", "subtask_name", "gcode_file", "gcode_start_time", "mc_percent",
	"layer_num", "total_layer_num", "mc_remaining_time", "print_error", "mapping", "ams_mapping",
}

// progressKeys belong to one job: a new job drops the last job's.
var progressKeys = []string{"layer_num", "mc_percent", "total_layer_num", "mc_remaining_time"}

// trayIdentity are the fields that say which filament a tray holds: a
// change to any of them drops the tray's K, which was the last filament's.
var trayIdentity = []string{"tray_type", "tray_color", "tray_info_idx", "tray_uuid", "tag_uid"}

// snapshotFields are the tray fields whose change is a tray change.
var snapshotFields = []string{"tray_type", "tray_sub_brands", "tray_color", "tray_info_idx", "tray_uuid", "tag_uid", "k"}

const (
	// maxK is the largest pressure advance K a report sends.
	maxK = 0.2
	// maxJobEstimate is the longest run a start estimated from progress
	// may imply.
	maxJobEstimate = 7 * 24 * time.Hour
)

type unitTray struct{ unit, tray int }

// State is the printer as the bridge knows it: a full report (pushall's
// answer) with every later change report merged in field by field. A field
// a change report leaves out is unchanged, never empty. It is Python's
// AmsState (layerdeck_ams.py 1.6.13 at material 94ad47cc).
type State struct {
	trays     map[unitTray]map[string]any
	external  map[int]map[string]any
	existBits *int
	models    map[int]string
	job       map[string]any
	complete  bool
	// active is the key of the job last seen on the printer, as Python's
	// PrintTracker keeps it: a report in a state it does not know leaves it,
	// IDLE and the job's end clear it. dropLegacy drops ams_mapping, which
	// older firmware sends once as a job starts, after the report that ended
	// that job (under its own key: an end with no key ends nothing), so it is
	// never read as the next job's.
	active     string
	dropLegacy bool
	// gcodeState is the last gcode_state sent as a string, as Python's
	// AmsState.gcode_state keeps it; the load detector reads it.
	gcodeState string
	// firmware is the printer's firmware version from get_version.
	firmware string
}

// NewState is an empty State.
func NewState() *State {
	return &State{
		trays: map[unitTray]map[string]any{}, external: map[int]map[string]any{},
		models: map[int]string{}, job: map[string]any{},
	}
}

// Complete is true once a full report was merged.
func (s *State) Complete() bool { return s.complete }

// HasModels is true once get_version named an AMS unit.
func (s *State) HasModels() bool { return len(s.models) > 0 }

// Firmware is the printer's firmware version from get_version's "ota"
// module, "" until a reply named a valid one.
func (s *State) Firmware() string { return s.firmware }

// idleStates are the gcode_state values in which no job holds the printer
// (Python's IDLE_STATES).
var idleStates = map[string]bool{"IDLE": true, "FINISH": true, "FAILED": true}

// InJob is true unless the printer said, in its last gcode_state, that it
// is idle or that its job ended. A printer that has not said yet may be in
// a job, as Python reads it.
func (s *State) InJob() bool { return !idleStates[strings.ToUpper(s.gcodeState)] }

// filament is what the tray of a flat slot says now (Python's
// AmsState.tray), each field stripped; empty for a tray it has not heard
// of.
func (s *State) filament(slot int) driver.Filament {
	var tray map[string]any
	if isExternal(slot) {
		tray = s.external[slot]
	} else {
		unit, t := unitAndTray(slot)
		tray = s.trays[unitTray{unit, t}]
	}
	return filamentOf(tray)
}

// filamentOf is a tray's filament fields, each str(v or "").strip().
func filamentOf(tray map[string]any) driver.Filament {
	return driver.Filament{
		Material: strip(tray["tray_type"]), Name: strip(tray["tray_sub_brands"]),
		ColourHex: strip(tray["tray_color"]), FilamentID: strip(tray["tray_info_idx"]),
		TrayUUID: strip(tray["tray_uuid"]), TagUID: strip(tray["tag_uid"]),
	}
}

// Apply merges one report and says whether what a tray holds changed.
func (s *State) Apply(msg map[string]any) bool {
	if info, ok := msg["info"].(map[string]any); ok && info["command"] == "get_version" {
		for unit, model := range modelsFromVersion(info) {
			s.models[unit] = model
		}
		if fw := firmwareFromVersion(info); fw != "" {
			s.firmware = fw
		}
	}
	pr, ok := msg["print"].(map[string]any)
	if !ok {
		return false
	}
	if gs, ok := pr["gcode_state"].(string); ok {
		s.gcodeState = gs
	}
	if s.dropLegacy {
		delete(s.job, "ams_mapping")
		s.dropLegacy = false
	}
	previous := jobKey(s.job)
	for _, k := range jobKeys {
		if v, ok := pr[k]; ok {
			s.job[k] = v
		}
	}
	if jobKey(s.job) != previous {
		for _, k := range progressKeys {
			if _, ok := pr[k]; !ok {
				delete(s.job, k)
			}
		}
	}
	before := s.snapshotKey()
	s.mergeExternal(pr)
	if ams, ok := pr["ams"].(map[string]any); ok {
		if v, ok := ams["tray_now"]; ok {
			s.job["tray_now"] = v
		}
		s.mergeAMS(ams)
	}
	s.followActive()
	return s.snapshotKey() != before
}

// followActive is PrintTracker.observe's view of the active job, which
// decides when ams_mapping is dropped.
func (s *State) followActive() {
	phase, key := phaseOf(s.job), jobKey(s.job)
	switch {
	case phase.Active() && key != "":
		s.active = key
	case phase.Ended() && s.active != "" && key == s.active:
		s.active = ""
		s.dropLegacy = true
	case phase == driver.PhaseIdle:
		s.active = ""
	}
}

func (s *State) mergeAMS(ams map[string]any) {
	if v, ok := ams["tray_exist_bits"]; ok {
		if bits, ok := hexInt(v); ok {
			s.existBits = &bits
		}
	}
	units, ok := ams["ams"].([]any)
	if !ok {
		return
	}
	if !s.complete && isFull(units, ams) {
		s.complete = true
	}
	for _, u := range units {
		s.mergeUnit(u)
	}
}

func (s *State) mergeExternal(pr map[string]any) {
	var entries []map[string]any
	if list, ok := pr["vir_slot"].([]any); ok {
		for _, e := range list {
			if m, ok := e.(map[string]any); ok {
				entries = append(entries, m)
			}
		}
	}
	if vt, ok := pr["vt_tray"].(map[string]any); ok {
		// Python's {"id": 254, **vt_tray}: an id of its own wins.
		entry := map[string]any{"id": float64(254)}
		for k, v := range vt {
			entry[k] = v
		}
		entries = append(entries, entry)
	}
	for _, tray := range entries {
		slot, ok := pyInt(tray["id"])
		if !ok || !isExternal(slot) {
			continue
		}
		current := s.external[slot]
		if current == nil {
			current = map[string]any{}
			s.external[slot] = current
		}
		mergeTray(current, tray)
	}
}

// isFull is a full report, as a pushall answer is: presence bits, and every
// unit listing its trays with their filament fields (or bare, when empty).
func isFull(units []any, ams map[string]any) bool {
	if _, ok := ams["tray_exist_bits"]; !ok || len(units) == 0 {
		return false
	}
	for _, u := range units {
		unit, ok := u.(map[string]any)
		if !ok {
			return false
		}
		trays, ok := unit["tray"].([]any)
		if !ok || len(trays) == 0 {
			return false
		}
		for _, t := range trays {
			tray, ok := t.(map[string]any)
			if !ok {
				return false
			}
			if _, typed := tray["tray_type"]; !onlyIDState(tray) && !typed {
				return false
			}
		}
	}
	return true
}

// onlyIDState: a tray with no keys but id and state, which is how a report
// says the tray was emptied.
func onlyIDState(tray map[string]any) bool {
	for k := range tray {
		if k != "id" && k != "state" {
			return false
		}
	}
	return true
}

func mergeTray(current, update map[string]any) {
	for _, k := range trayIdentity {
		if v, ok := update[k]; ok && !sameJSON(current[k], v) {
			delete(current, "k")
			break
		}
	}
	for k, v := range update {
		current[k] = v
	}
}

func (s *State) mergeUnit(u any) {
	unit, ok := u.(map[string]any)
	if !ok {
		return
	}
	unitID, ok := pyInt(unit["id"])
	if !ok {
		return
	}
	trays, _ := unit["tray"].([]any)
	for _, t := range trays {
		tray, ok := t.(map[string]any)
		if !ok {
			continue
		}
		trayID, ok := pyInt(tray["id"])
		if !ok {
			continue
		}
		if _, ok := flatSlot(unitID, trayID); !ok {
			continue
		}
		key := unitTray{unitID, trayID}
		if onlyIDState(tray) {
			s.trays[key] = map[string]any{"id": tray["id"], "_emptied": true}
			continue
		}
		merged := s.trays[key]
		if merged == nil {
			merged = map[string]any{}
			s.trays[key] = merged
		}
		delete(merged, "_emptied")
		mergeTray(merged, tray)
	}
}

func hasMeta(tray map[string]any) bool {
	return strip(tray["tray_type"]) != "" || truthy(tray["tray_info_idx"])
}

func (s *State) trayState(key unitTray, tray map[string]any) driver.TrayState {
	var present *bool
	if s.existBits != nil && key.unit < maxUnits {
		p := *s.existBits>>(key.unit*slotsPerUnit+key.tray)&1 == 1
		present = &p
	}
	if (present != nil && !*present) || tray["_emptied"] == true {
		return driver.TrayEmpty
	}
	if hasMeta(tray) || nonzero(tray["tray_uuid"]) || nonzero(tray["tag_uid"]) {
		return driver.TrayLoaded
	}
	if present != nil && *present {
		return driver.TrayUnidentified
	}
	return driver.TrayEmpty
}

// externalState: a holder has no sensor, so blank filament fields mean
// nothing is mounted.
func externalState(tray map[string]any) driver.TrayState {
	if hasMeta(tray) {
		return driver.TrayLoaded
	}
	return driver.TrayEmpty
}

func (s *State) snapshotKey() string {
	flat := map[string][]any{}
	for key, tray := range s.trays {
		flat[keyName(key)] = fieldValues(tray)
	}
	for slot, tray := range s.external {
		flat["ext/"+itoa(slot)] = fieldValues(tray)
	}
	data, _ := json.Marshal([]any{flat, s.existBits})
	return string(data)
}

func fieldValues(tray map[string]any) []any {
	out := make([]any, len(snapshotFields))
	for i, k := range snapshotFields {
		out[i] = tray[k]
	}
	return out
}

func keyName(k unitTray) string { return itoa(k.unit) + "/" + itoa(k.tray) }

func (s *State) modelOf(unit int, defaultModel string) string {
	if m, ok := s.models[unit]; ok {
		return m
	}
	if unit >= htUnitBase {
		return "AMS HT"
	}
	return defaultModel
}

// Report is every slot, in Python's order: AMS trays by unit and tray, then
// the external holders. defaultModel names a unit get_version did not.
func (s *State) Report(defaultModel string) driver.TrayReport {
	keys := make([]unitTray, 0, len(s.trays))
	for k := range s.trays {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].unit != keys[j].unit {
			return keys[i].unit < keys[j].unit
		}
		return keys[i].tray < keys[j].tray
	})
	var trays []driver.Tray
	for _, k := range keys {
		slot, ok := flatSlot(k.unit, k.tray)
		if !ok {
			continue
		}
		tray := s.trays[k]
		trays = append(trays, trayEntry(slot, s.modelOf(k.unit, defaultModel), s.trayState(k, tray), tray))
	}
	slots := make([]int, 0, len(s.external))
	for slot := range s.external {
		slots = append(slots, slot)
	}
	sort.Ints(slots)
	for _, slot := range slots {
		tray := s.external[slot]
		trays = append(trays, trayEntry(slot, "", externalState(tray), tray))
	}
	return driver.TrayReport{Complete: s.complete, Trays: trays}
}

func trayEntry(slot int, model string, state driver.TrayState, tray map[string]any) driver.Tray {
	entry := driver.Tray{Slot: slot, AMSModel: model, State: state}
	if state != driver.TrayLoaded {
		return entry
	}
	filament := filamentOf(tray)
	entry.Filament = &filament
	if k, ok := pyFloat(tray["k"]); ok && k > 0 && k <= maxK {
		entry.KValue = &k
	}
	if remain, ok := pyInt(tray["remain"]); ok && remain >= 0 && remain <= 100 {
		entry.RemainPct = &remain
	}
	return entry
}

// Job is the job as the merged report says it, at now.
func (s *State) Job(now time.Time) driver.Job {
	j := driver.Job{
		Phase:        phaseOf(s.job),
		Key:          jobKey(s.job),
		Name:         pyStr(s.job["subtask_name"]),
		File:         pyStr(s.job["gcode_file"]),
		Percent:      intPtr(s.job["mc_percent"]),
		Layer:        intPtr(s.job["layer_num"]),
		TotalLayers:  intPtr(s.job["total_layer_num"]),
		RemainingMin: intPtr(s.job["mc_remaining_time"]),
		Mapping:      decodeMapping(s.job),
		Tray:         trayNowSlot(s.job["tray_now"]),
	}
	if e, ok := pyInt(s.job["print_error"]); ok {
		j.PrintError = e
	}
	if j.Key != "" {
		j.StartedAt = jobStartTime(s.job, now)
	}
	return j
}

func phaseOf(job map[string]any) driver.Phase {
	switch strings.ToUpper(pyStr(job["gcode_state"])) {
	case "IDLE":
		return driver.PhaseIdle
	case "PREPARE":
		return driver.PhasePreparing
	case "RUNNING":
		return driver.PhaseRunning
	case "PAUSE":
		return driver.PhasePaused
	case "FINISH":
		return driver.PhaseFinished
	case "FAILED":
		return driver.PhaseFailed
	}
	return driver.PhaseUnknown
}

// jobKey is the job's task_id, or "local-<start>" for a job started from the
// printer's storage with task_id "0", or "" when neither is known.
func jobKey(job map[string]any) string {
	task := strip(job["task_id"])
	if task != "" && task != "0" {
		return pyfmt.Cut(task, 64)
	}
	if started, ok := printerStartTime(job); ok {
		return pyfmt.Cut("local-"+itoa(started), 64)
	}
	return ""
}

// printerStartTime is gcode_start_time when it is a plausible Unix time.
// A P2S sends none.
func printerStartTime(job map[string]any) (int, bool) {
	started, ok := pyInt(strip(job["gcode_start_time"]))
	if !ok || started <= 1_000_000_000 {
		return 0, false
	}
	return started, true
}

// jobStartTime is when a job just seen began: the printer's start time, or
// for a job seen already under way (RUNNING or PAUSE, 1-99 %, minutes left
// known), now less the time it has run, from mc_percent and
// mc_remaining_time; else now.
func jobStartTime(job map[string]any, now time.Time) time.Time {
	if started, ok := printerStartTime(job); ok {
		return time.Unix(int64(started), 0).UTC()
	}
	nowS := time.Unix(now.Unix(), 0).UTC()
	state := strings.ToUpper(pyStr(job["gcode_state"]))
	percent, okP := pyInt(job["mc_percent"])
	remaining, okR := pyInt(job["mc_remaining_time"])
	if (state != "RUNNING" && state != "PAUSE") || !okP || !okR {
		return nowS
	}
	if percent < 1 || percent > 99 || remaining < 0 {
		return nowS
	}
	elapsed := int(pyfmt.Round(float64(remaining)*60*float64(percent)/float64(100-percent), 0))
	if elapsed <= 0 || time.Duration(elapsed)*time.Second > maxJobEstimate {
		return nowS
	}
	return nowS.Add(-time.Duration(elapsed) * time.Second)
}
