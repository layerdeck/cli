package watcher

import (
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/pyfmt"
)

const (
	// maxTraysUsed is the server's limit on trays_used.
	maxTraysUsed = 64
	// maxRemembered is how many jobs the tracker remembers reporting.
	maxRemembered = 50
	// maxMapping is the server's limit on a print event's mapping
	// (docs/contracts/print-events.md): the slicer's filaments past it are
	// not sent.
	maxMapping = 64
)

// JobEvent is one body of POST /v1/printers/{id}/print-events
// (docs/contracts/print-events.md in layerdeck/material).
type JobEvent struct {
	State          string `json:"state"`
	TaskID         string `json:"task_id"`
	SubtaskName    string `json:"subtask_name"`
	GcodeFile      string `json:"gcode_file"`
	StartedAt      string `json:"started_at"`
	EndedAt        string `json:"ended_at,omitempty"`
	FailureLayer   *int   `json:"failure_layer,omitempty"`
	FailurePercent *int   `json:"failure_percent,omitempty"`
	PrintError     int    `json:"print_error,omitempty"`
	Mapping        []*int `json:"mapping,omitempty"`
	TraysUsed      []int  `json:"trays_used,omitempty"`
}

type activeJob struct {
	key            string
	startedAt      time.Time
	cancelled      bool
	layer, percent *int
	mapping        []*int
	trays          []int
}

// Tracker follows the job on a printer across reconnects and reports each
// start and end once. It is Python 1.6.13's PrintTracker over driver.Job.
// The server is idempotent too, on (printer, task_id, state).
type Tracker struct {
	active   *activeJob
	reported map[string]map[string]bool
	order    []string
}

// Observe reads the job after one report and returns the events it adds.
func (t *Tracker) Observe(job driver.Job, now time.Time) []JobEvent {
	var events []JobEvent
	switch {
	case job.Phase.Active() && job.Key != "":
		if t.active == nil || t.active.key != job.Key {
			t.active = &activeJob{key: job.Key, startedAt: job.StartedAt}
		}
		t.follow(job, job.Phase == driver.PhaseRunning)
		if t.mark(job.Key, "started") {
			events = append(events, t.event("started", job, now))
		}
	// An end ends the active job only under its key, as in Python (whose
	// `active["key"] in (key, None)` cannot match None: an active key is
	// never empty). An end with no key ends nothing.
	case job.Phase.Ended() && t.active != nil && t.active.key == job.Key:
		t.follow(job, false)
		if job.PrintError == driver.CancelledError {
			t.active.cancelled = true
		}
		if t.mark(t.active.key, "ended") {
			outcome := "failed"
			switch {
			case job.Phase == driver.PhaseFinished:
				outcome = "completed"
			case t.active.cancelled:
				outcome = "cancelled"
			}
			events = append(events, t.event(outcome, job, now))
		}
		t.active = nil
	case job.Phase == driver.PhaseIdle && t.active != nil:
		// Back to idle with no end (a power cycle, an end never seen): the
		// outcome is unknown, so nothing is reported.
		logx.Warnf("print job %s ended without a result; not reported", t.active.key)
		t.active = nil
	}
	return events
}

// Active is the key of the job on the printer, or "".
func (t *Tracker) Active() string {
	if t.active == nil {
		return ""
	}
	return t.active.key
}

// mark is true the first time; it remembers the last maxRemembered jobs.
func (t *Tracker) mark(key, what string) bool {
	if t.reported == nil {
		t.reported = map[string]map[string]bool{}
	}
	seen, ok := t.reported[key]
	if !ok {
		seen = map[string]bool{}
		t.reported[key] = seen
		t.order = append(t.order, key)
	}
	if seen[what] {
		return false
	}
	seen[what] = true
	for len(t.order) > maxRemembered {
		delete(t.reported, t.order[0])
		t.order = t.order[1:]
	}
	return true
}

// follow records the layer, percent and trays only while running, and keeps
// the last values seen: an end report may reset them to 0.
func (t *Tracker) follow(job driver.Job, running bool) {
	a := t.active
	if running {
		if job.Layer != nil && *job.Layer >= 0 {
			a.layer = job.Layer
		}
		if job.Percent != nil && *job.Percent >= 0 && *job.Percent <= 100 {
			a.percent = job.Percent
		}
		// Every tray fed from while running, first use first: the fallback
		// for firmware that sends no mapping.
		if job.Tray != nil && !contains(a.trays, *job.Tray) && len(a.trays) < maxTraysUsed {
			a.trays = append(a.trays, *job.Tray)
		}
	}
	if job.PrintError == driver.CancelledError {
		a.cancelled = true
	}
	if job.Mapping != nil {
		a.mapping = job.Mapping
	}
}

func (t *Tracker) event(state string, job driver.Job, now time.Time) JobEvent {
	a := t.active
	started := a.startedAt
	if started.IsZero() {
		started = now
	}
	e := JobEvent{
		State: state, TaskID: a.key,
		SubtaskName: pyfmt.Cut(job.Name, 255), GcodeFile: pyfmt.Cut(job.File, 512),
		StartedAt: utc(started),
	}
	if state != "started" {
		e.EndedAt = utc(now)
	}
	if state == "failed" || state == "cancelled" {
		e.FailureLayer, e.FailurePercent = a.layer, a.percent
	}
	if state == "failed" {
		e.PrintError = job.PrintError
	}
	if a.mapping != nil {
		e.Mapping = a.mapping[:min(len(a.mapping), maxMapping)]
	}
	if len(a.trays) > 0 {
		e.TraysUsed = append([]int(nil), a.trays...)
	}
	return e
}

func utc(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05Z") }

func contains(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
