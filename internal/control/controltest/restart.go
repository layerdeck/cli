package controltest

// Restart is the control.RestartHandler method: it records "restart".
func (f *FakeDaemon) Restart() { f.record("restart") }
