package watcher

import (
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

const (
	// progressMinInterval is the least time between two reports of a job.
	progressMinInterval = 20 * time.Second
	// progressKeepalive: a report with nothing changed, so a quiet watcher
	// reads as stale on the website.
	progressKeepalive = 60 * time.Second
	// maxProgressCount is the server's limit on a layer, a layer count and
	// the minutes left.
	maxProgressCount = 1_000_000
)

// Progress is one body of PUT /v1/printers/{id}/jobs/{task}/progress.
type Progress struct {
	Percent      int  `json:"percent"`
	Layer        *int `json:"layer,omitempty"`
	TotalLayers  *int `json:"total_layers,omitempty"`
	RemainingMin *int `json:"remaining_min,omitempty"`
}

// progressBody is the report for a job, or nil without a usable percent. A
// total of 0 layers is left out: it means not known.
func progressBody(job driver.Job) *Progress {
	if job.Percent == nil || *job.Percent < 0 || *job.Percent > 100 {
		return nil
	}
	p := &Progress{Percent: *job.Percent}
	in := func(v *int, zero bool) *int {
		if v == nil || *v < 0 || *v > maxProgressCount || (*v == 0 && !zero) {
			return nil
		}
		return v
	}
	p.Layer = in(job.Layer, true)
	p.TotalLayers = in(job.TotalLayers, false)
	p.RemainingMin = in(job.RemainingMin, true)
	return p
}

// pacer decides when a running job's progress is due: when the whole
// percent or the layer changed, at most every progressMinInterval, and every
// progressKeepalive while the job is on the plate. It is the deciding half
// of Python 1.6.13's ProgressReporter; the watcher sends.
type pacer struct {
	key       string
	sentAt    time.Time
	mark      [2]int // percent, layer (-1 for none)
	ended     map[string]bool
	order     []string
	holdUntil time.Time
}

// due is the report to send now, or nil. ready is false while the job's
// start event is not yet saved: the server binds the job to a print on it.
func (p *pacer) due(job driver.Job, ready bool, now time.Time) *Progress {
	if job.Key == "" || (job.Phase != driver.PhaseRunning && job.Phase != driver.PhasePaused) || !ready || p.ended[job.Key] {
		return nil
	}
	if job.Key != p.key {
		p.key, p.sentAt = job.Key, time.Time{}
	}
	if now.Before(p.holdUntil) {
		return nil
	}
	body := progressBody(job)
	if body == nil {
		return nil
	}
	mark := [2]int{body.Percent, -1}
	if body.Layer != nil {
		mark[1] = *body.Layer
	}
	if !p.sentAt.IsZero() {
		age := now.Sub(p.sentAt)
		if age < progressMinInterval || (mark == p.mark && age < progressKeepalive) {
			return nil
		}
	}
	p.sentAt, p.mark = now, mark
	return body
}

// hold stops reports until until (after a 429).
func (p *pacer) hold(until time.Time) { p.holdUntil = until }

// end stops reports of a job the server says is no longer printing (a 409).
func (p *pacer) end(key string) {
	if p.ended == nil {
		p.ended = map[string]bool{}
	}
	if !p.ended[key] {
		p.ended[key] = true
		p.order = append(p.order, key)
	}
	for len(p.order) > maxRemembered {
		delete(p.ended, p.order[0])
		p.order = p.order[1:]
	}
}
