package daemon

import (
	"context"
	"time"

	"github.com/layerdeck/cli/internal/update"
)

// UpdateName is the update part's name in the supervisor.
const UpdateName = "update"

// Holder is a worker that may hold in memory what a restart would lose:
// a printer watcher with a job event not yet in the outbox.
type Holder interface {
	Holding() bool
}

// holding reports whether a running worker holds something a restart
// would lose.
func (s *Supervisor) holding() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.running {
		if h, ok := e.worker.(Holder); ok && !e.ended() && h.Holding() {
			return true
		}
	}
	return false
}

// quiet is when an update may restart the daemon: no watcher holds a job
// event in memory, and no flush of the outbox is under way.
func (d *Daemon) quiet() bool {
	return !d.sup.holding() && !d.o.Store.Flushing()
}

// updateWorker runs the automatic update while the config turns it on:
// a look every UpdateEvery (Options.Update decides whether one is due),
// one when a release event's random wait ends, and a restart once it
// installed a release and the daemon is quiet.
type updateWorker struct{ d *Daemon }

func (w *updateWorker) Name() string        { return UpdateName }
func (w *updateWorker) Fingerprint() string { return "" }

func (w *updateWorker) Run(ctx context.Context, report func(state, detail string)) error {
	d := w.d
	tick := time.NewTicker(d.o.UpdateEvery)
	defer tick.Stop()
	hint := ""
	for {
		applied, err := d.o.Update(ctx, update.LookOptions{Quiet: d.quiet, Hint: hint, Step: d.autoStep(ctx)})
		hint = ""
		if ctx.Err() == nil {
			d.autoEnded(ctx, applied, err)
		}
		switch {
		case applied != "":
			// The download may have taken minutes: quiet is asked again
			// right before the restart, and waited for.
			report("installed", applied)
			d.restartWhenQuiet(0)
			<-ctx.Done()
			return nil
		case err != nil:
			report("retrying", err.Error())
		default:
			report("idle", "")
		}
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case hint = <-d.updateHint:
			// A release event's wait ended: look now, past the last
			// look's CheckEvery when it did not find that version.
		}
	}
}
