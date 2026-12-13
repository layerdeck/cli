package controltest

import "github.com/layerdeck/cli/internal/control"

// Restart is the control.RestartHandler method: it answers what
// OnRestart set, and once the answer is delivered records "restart" and
// takes the status OnRestart set, as a daemon that started again does.
func (f *FakeDaemon) Restart() (control.RestartInfo, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	next, info := f.restarted, f.restartInfo
	return info, func() {
		f.record("restart")
		if next != nil {
			f.SetStatus(*next)
		}
	}
}

// OnRestart sets daemon.restart's answer, and the status the fake reports
// after it: the restarted daemon's.
func (f *FakeDaemon) OnRestart(info control.RestartInfo, after control.Status) {
	f.mu.Lock()
	f.restartInfo, f.restarted = info, &after
	f.mu.Unlock()
}
