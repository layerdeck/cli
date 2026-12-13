package bambu

import (
	"sort"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// Filament loads outside a print, as Python 1.6.13's LoadDetector finds
// them (layerdeck_ams.py at material 94ad47cc; docs/contracts/print-events.md,
// "Filament loads"). Loading or swapping a spool from the printer's screen
// purges filament no slice accounts for.
//
// What the printer reports, as Bambu Studio and ha-bambulab read it (none
// of it seen in a capture of a real load yet):
//   - print.ams.tray_now: the tray feeding the nozzle, a flat index, 254
//     the external spool, 255 none.
//   - print.device.extruder.info[].snow (newer and dual-nozzle firmware):
//     the same per extruder, as unit << 8 | tray; tray 0xFF is none.
//   - print.ams_status: high byte 0x01 while a filament change runs.
//   - print.stg_cur: 4 changing filament, 22 unloading, 24 loading.
//
// The driver finds the loads; the watcher waits out their settle time, in
// which a job that starts claims them (its own first load), and reports
// them.
const (
	// amsMainFilamentChange is ams_status's high byte while a filament
	// change runs.
	amsMainFilamentChange = 0x01
	// noExtruderTray is snow's tray byte when the extruder holds nothing.
	noExtruderTray = 0xFF
)

// loadStages are the stg_cur values of a filament change.
var loadStages = map[int]bool{4: true, 22: true, 24: true}

// snowSlot is an extruder's snow (unit << 8 | tray) as the flat slot; nil
// when the extruder holds nothing. Units 254 and 255 are the external
// holders, which keep their ids.
func snowSlot(v any) *int {
	n, ok := pyInt(v)
	if !ok || n < 0 || n&0xFF == noExtruderTray || n == unusedFilament {
		return nil
	}
	return mappingSlotOf(n)
}

// feed is the tray feeding one extruder, nil for none.
type feed struct {
	extruder int
	slot     *int
}

// feedingSlots is the tray each extruder is fed from, for the extruders
// this report names, in its order: device.extruder.info when it names one,
// else tray_now (extruder 0). Empty when the report says nothing about it.
// A later entry for the same extruder wins, as in Python's dict.
func feedingSlots(pr map[string]any) []feed {
	var out []feed
	put := func(ext int, slot *int) {
		for i := range out {
			if out[i].extruder == ext {
				out[i].slot = slot
				return
			}
		}
		out = append(out, feed{ext, slot})
	}
	device, _ := pr["device"].(map[string]any)
	extruder, _ := device["extruder"].(map[string]any)
	if info, ok := extruder["info"].([]any); ok {
		for _, e := range info {
			entry, ok := e.(map[string]any)
			if !ok {
				continue
			}
			snow, has := entry["snow"]
			if id, ok := pyInt(entry["id"]); ok && has {
				put(id, snowSlot(snow))
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if ams, ok := pr["ams"].(map[string]any); ok {
		if v, ok := ams["tray_now"]; ok {
			put(0, trayNowSlot(v))
		}
	}
	return out
}

// change is a change of the tray feeding one extruder, still running.
type change struct {
	from, to *int
	at       time.Time
	inJob    bool
}

// LoadDetector finds filament loads done while no job runs: loading a
// spool, or swapping one, from the printer's screen. It is Python's
// LoadDetector up to the settle time, which the watcher keeps.
//
// A load is the tray feeding an extruder changing to a tray (from another
// one or from none) and the change finishing: the AMS no longer reports a
// filament change and the stage is no longer a filament stage. It counts
// only when no job was active at any point of it. An unload (the tray
// going to none) is never one: the filament goes back to the AMS.
//
// The first report is a baseline, not a change: a session that starts
// while a tray is loaded reports nothing for it. A change already running
// at the baseline is followed to its end and reported then. A session
// makes a new detector, as Python resets its own on each connect.
type LoadDetector struct {
	feeding   map[int]*int
	amsStatus *int
	stage     *int
	changes   map[int]*change
	finished  []driver.Load
}

// NewLoadDetector is a detector that has seen no report.
func NewLoadDetector() *LoadDetector {
	return &LoadDetector{feeding: map[int]*int{}, changes: map[int]*change{}}
}

func (d *LoadDetector) busy() bool {
	if d.amsStatus != nil && (*d.amsStatus>>8)&0xFF == amsMainFilamentChange {
		return true
	}
	return d.stage != nil && loadStages[*d.stage]
}

// Observe reads one report, already merged into state, seen at now.
func (d *LoadDetector) Observe(msg map[string]any, state *State, now time.Time) {
	pr, ok := msg["print"].(map[string]any)
	if !ok {
		return
	}
	if v, ok := pr["ams_status"]; ok {
		if n, ok := pyInt(v); ok {
			d.amsStatus = &n
		}
	}
	if v, ok := pr["stg_cur"]; ok {
		if n, ok := pyInt(v); ok {
			d.stage = &n
		}
	}
	d.follow(feedingSlots(pr), state, now)
}

func (d *LoadDetector) follow(feeds []feed, state *State, now time.Time) {
	inJob := state.InJob()
	if inJob {
		// A job claims every change in progress: its slice accounts for it.
		for _, c := range d.changes {
			c.inJob = true
		}
	}
	for _, fd := range feeds {
		before, seen := d.feeding[fd.extruder]
		d.feeding[fd.extruder] = fd.slot
		if !seen {
			// The baseline. A change already running is followed to its end.
			if d.busy() {
				d.changes[fd.extruder] = &change{to: fd.slot, at: now, inJob: inJob}
			}
			continue
		}
		if sameSlot(fd.slot, before) {
			continue
		}
		c := d.changes[fd.extruder]
		if c == nil {
			c = &change{from: before, at: now, inJob: inJob}
			d.changes[fd.extruder] = c
		}
		c.to, c.at, c.inJob = fd.slot, now, c.inJob || inJob
	}
	if d.busy() {
		return
	}
	extruders := make([]int, 0, len(d.changes))
	for ext := range d.changes {
		extruders = append(extruders, ext)
	}
	sort.Ints(extruders)
	for _, ext := range extruders {
		c := d.changes[ext]
		if c.to == nil || sameSlot(c.to, c.from) || c.inJob {
			// An unload, no change after all, or a job's own load.
			continue
		}
		slot := *c.to
		load := driver.Load{Extruder: ext, Slot: slot, PreviousSlot: c.from, At: c.at, Filament: state.filament(slot)}
		if !isExternal(slot) {
			unit, _ := unitAndTray(slot)
			load.Unit = &unit
		}
		d.finished = append(d.finished, load)
	}
	clear(d.changes)
}

// Report is the loads finished since the last Report, and whether a job
// may hold the printer now.
func (d *LoadDetector) Report(state *State) driver.LoadReport {
	r := driver.LoadReport{Finished: d.finished, InJob: state.InJob()}
	d.finished = nil
	return r
}

func sameSlot(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// unitAndTray is the inverse of flatSlot.
func unitAndTray(slot int) (unit, tray int) {
	if slot >= htSlotBase {
		return htUnitBase + slot - htSlotBase, 0
	}
	return slot / slotsPerUnit, slot % slotsPerUnit
}
