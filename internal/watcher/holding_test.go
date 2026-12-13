package watcher

import (
	"sync/atomic"
	"testing"
)

// A job event in memory, with no server to save it for, holds the watcher;
// saved in the outbox, it no longer does.
func TestAWatcherHoldsWhileAJobEventIsInMemory(t *testing.T) {
	r := newRig(t, printerConfig())
	var broken atomic.Bool
	broken.Store(true)
	r.w.deps.Settings = settingsSwitch(r, &broken)
	if r.w.Holding() {
		t.Fatal("a new watcher holds an event")
	}
	r.run()
	s := r.session()
	s.events <- runningJob(r, "job/1")
	eventually(t, "the event held in memory", r.w.Holding)
	broken.Store(false)
	eventually(t, "the event saved and nothing held", func() bool { return r.store.Count() == 1 && !r.w.Holding() })
}
