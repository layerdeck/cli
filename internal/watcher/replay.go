package watcher

import (
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// LoadReplay runs a recording's filament loads through the watcher's
// settle time, as the watcher would report them (Python's replay_loads):
// how a real capture becomes a test. It sends nothing.
type LoadReplay struct {
	settler loadSettler
	bodies  []LoadBody
	last    time.Time
}

// Observe takes the loads a report gave, heard at.
func (r *LoadReplay) Observe(loads driver.LoadReport, at time.Time) {
	r.bodies = append(r.bodies, r.settler.observe(loads, at)...)
	r.last = at
}

// End lets the loads still settling settle, as no job starts after the
// recording, and returns every load in the order the watcher reports them.
func (r *LoadReplay) End() []LoadBody {
	r.bodies = append(r.bodies, r.settler.tick(r.last.Add(loadSettle), false)...)
	return r.bodies
}
