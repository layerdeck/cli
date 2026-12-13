package daemon

import (
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/logx"
)

// A printer takes few MQTT connections, so while another command (layerdeck
// ams) uses one, the daemon stops following it: printer.pause takes a lease,
// and until it ends, is renewed or resumed, the printer's part runs a
// pausedWorker in place of its watcher. A command that crashes leaves a
// lease that ends by itself.
const (
	// StatePaused is a paused printer's state. It is not a problem.
	StatePaused = "paused"
	// PausedDetail says why.
	PausedDetail = "layerdeck ams is using the printer"
	// pauseWait bounds how long Pause waits for the watcher to stop.
	pauseWait = 5 * time.Second
)

// Pause is printer.pause: stop following serial until the lease ends. It
// returns once the printer's watcher has stopped, or after pauseWait.
func (d *Daemon) Pause(serial string, lease time.Duration) {
	d.mu.Lock()
	if d.pauses == nil {
		d.pauses = map[string]time.Time{}
	}
	_, renewed := d.pauses[serial]
	d.pauses[serial] = time.Now().Add(lease)
	d.mu.Unlock()
	if !renewed {
		logx.Infof("%s: another command uses the printer; its watcher stops for up to %s", serial, lease)
	}
	d.Reload()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	limit := time.NewTimer(pauseWait)
	defer limit.Stop()
	for !d.steppedAside("printer/" + serial) {
		select {
		case <-tick.C:
		case <-limit.C:
			logx.Warnf("%s: the watcher did not stop within %s of the pause", serial, pauseWait)
			return
		}
	}
}

// Resume is printer.resume: follow serial again now.
func (d *Daemon) Resume(serial string) {
	d.mu.Lock()
	_, paused := d.pauses[serial]
	delete(d.pauses, serial)
	d.mu.Unlock()
	if paused {
		logx.Infof("%s: the other command is done with the printer; following it again", serial)
	}
	d.Reload()
}

// steppedAside is true when part name is paused, or not running at all.
func (d *Daemon) steppedAside(name string) bool {
	for _, p := range d.sup.States() {
		if p.Name == name {
			return p.State == StatePaused
		}
	}
	return true
}

// paused drops the leases that have ended and returns the serials still
// paused, sorted. Called with d.mu held.
func (d *Daemon) paused(now time.Time) []string {
	for serial, until := range d.pauses {
		if !now.Before(until) {
			delete(d.pauses, serial)
			logx.Infof("%s: the pause ended; following the printer again", serial)
		}
	}
	return slices.Sorted(maps.Keys(d.pauses))
}

// withPauses puts a pausedWorker in place of each paused printer's watcher.
func withPauses(ws []Worker, paused []string) []Worker {
	for i, w := range ws {
		serial, ok := strings.CutPrefix(w.Name(), "printer/")
		if ok && slices.Contains(paused, serial) {
			ws[i] = &pausedWorker{name: w.Name()}
		}
	}
	return ws
}

// pausedWorker holds a paused printer's place: it reports StatePaused and
// waits. Its fingerprint differs from every watcher's, so a pause and its
// end each restart the part.
type pausedWorker struct{ name string }

func (w *pausedWorker) Name() string        { return w.name }
func (w *pausedWorker) Fingerprint() string { return StatePaused }

func (w *pausedWorker) Run(ctx context.Context, report func(state, detail string)) error {
	report(StatePaused, PausedDetail)
	<-ctx.Done()
	return nil
}
