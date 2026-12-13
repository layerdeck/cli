package daemon

import "errors"

// ErrRestart is Run's answer when it stopped to start again with the
// binary now in place: the caller starts it (layerdeck run executes the
// new binary in its place).
var ErrRestart = errors.New("the daemon stopped to start again with the updated binary")

// Restart is daemon.restart: stop every part and end Run with ErrRestart.
func (d *Daemon) Restart() {
	select {
	case d.restart <- struct{}{}:
	default: // a restart is already asked for
	}
}
