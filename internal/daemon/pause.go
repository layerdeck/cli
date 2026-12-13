package daemon

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
)

// A printer takes few MQTT connections, so while another command (layerdeck
// ams) uses one, the daemon stops following it: printer.pause takes a lease,
// and while any lease on the printer is left the printer's part runs a
// pausedWorker in place of its watcher. Each command holds a lease of its
// own, so one never shortens or ends another's. A command that crashes
// leaves a lease that ends by itself.
const (
	// StatePaused is a paused printer's state. It is not a problem.
	StatePaused = "paused"
	// PausedDetail says why.
	PausedDetail = "layerdeck ams is using the printer"
	// pauseWait bounds how long Pause waits for the watcher to stop.
	pauseWait = 5 * time.Second
)

// Pause is printer.pause: stop following serial until the lease ends.
// With id "" it takes a new lease, else it renews lease id (taking it
// again if it has ended). It returns the lease's id once the printer's
// watcher has stopped. A watcher still running after the pause wait is an
// error; the lease is kept, so the watcher stays stopped once it ends.
func (d *Daemon) Pause(serial string, lease time.Duration, id string) (string, error) {
	if id == "" {
		id = control.NewRunID()
	}
	d.mu.Lock()
	if d.pauses == nil {
		d.pauses = map[string]map[string]time.Time{}
	}
	leases := d.pauses[serial]
	if leases == nil {
		leases = map[string]time.Time{}
		d.pauses[serial] = leases
	}
	first := len(leases) == 0
	leases[id] = time.Now().Add(lease)
	d.mu.Unlock()
	if first {
		logx.Infof("%s: another command uses the printer; its watcher stops for up to %s", serial, lease)
	}
	d.Reload()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	limit := time.NewTimer(d.o.PauseWait)
	defer limit.Stop()
	for !d.steppedAside("printer/" + serial) {
		select {
		case <-tick.C:
		case <-limit.C:
			logx.Warnf("%s: the watcher did not stop within %s of the pause", serial, d.o.PauseWait)
			return id, fmt.Errorf("the watcher of printer %s did not stop within %s, so it may still hold a connection to the printer",
				serial, d.o.PauseWait)
		}
	}
	return id, nil
}

// Resume is printer.resume: end lease id on serial. The printer is
// followed again once no lease is left.
func (d *Daemon) Resume(serial, id string) {
	d.mu.Lock()
	leases := d.pauses[serial]
	_, held := leases[id]
	delete(leases, id)
	last := held && len(leases) == 0
	if len(leases) == 0 {
		delete(d.pauses, serial)
	}
	d.mu.Unlock()
	if last {
		logx.Infof("%s: the other command is done with the printer; following it again", serial)
		d.Reload()
	}
}

// steppedAside is true when part name is paused, or not running at all,
// and no worker of that name is still stopping.
func (d *Daemon) steppedAside(name string) bool {
	if d.sup.Stopping(name) {
		return false
	}
	for _, p := range d.sup.States() {
		if p.Name == name {
			return p.State == StatePaused
		}
	}
	return true
}

// paused drops the leases that have ended, each on its own, and returns
// the serials that still hold a lease, sorted. Called with d.mu held.
func (d *Daemon) paused(now time.Time) []string {
	for serial, leases := range d.pauses {
		for id, until := range leases {
			if !now.Before(until) {
				delete(leases, id)
			}
		}
		if len(leases) == 0 {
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
