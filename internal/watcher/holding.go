package watcher

// Holding reports whether a job event waits in this watcher's memory, not
// yet saved in the outbox: a restart now would lose it. The daemon asks
// before it installs an update.
func (w *Watcher) Holding() bool { return w.holding.Load() }
