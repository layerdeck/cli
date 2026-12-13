package daemon

import (
	"errors"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
)

// ErrRestart is Run's answer when it stopped to start again with the
// binary now in place: the caller starts it (layerdeck run executes the
// new binary in its place).
var ErrRestart = errors.New("the daemon stopped to start again with the updated binary")

// Restart is daemon.restart, sent by layerdeck update once it replaced the
// binary: the daemon restarts as soon as quiet says a restart loses
// nothing, and after QuietWait anyway. The restart starts only once the
// answer has reached the client.
func (d *Daemon) Restart() (control.RestartInfo, func()) {
	info := control.RestartInfo{Executable: d.o.Executable, Version: d.o.Version, Now: d.quiet()}
	if !info.Now {
		info.WaitSeconds = int((d.o.QuietWait + time.Second - 1) / time.Second)
	}
	return info, func() { d.restartWhenQuiet(d.o.QuietWait) }
}

// restartWhenQuiet ends Run with ErrRestart once quiet, looking every
// QuietPoll. A bound above 0 is the longest it waits: then it restarts
// anyway and logs why; 0 waits as long as it takes (an automatic update,
// which never cuts off a job event or a flush). Several calls share one
// wait, ending at the earliest bound.
func (d *Daemon) restartWhenQuiet(bound time.Duration) {
	d.mu.Lock()
	if bound > 0 {
		if by := time.Now().Add(bound); d.restartBy.IsZero() || by.Before(d.restartBy) {
			d.restartBy = by
		}
	}
	first := !d.restartWanted
	d.restartWanted = true
	d.mu.Unlock()
	if first {
		go d.waitForQuiet()
	}
}

func (d *Daemon) waitForQuiet() {
	tick := time.NewTicker(d.o.QuietPoll)
	defer tick.Stop()
	told := false
	for {
		if d.quiet() {
			d.restartNow()
			return
		}
		d.mu.Lock()
		by := d.restartBy
		d.mu.Unlock()
		if !by.IsZero() && !time.Now().Before(by) {
			logx.Warnf("the daemon restarts with the updated binary although %s: it waited %s for that to end", d.busy(), d.o.QuietWait)
			d.restartNow()
			return
		}
		if !told {
			logx.Infof("the daemon waits to restart with the updated binary: %s", d.busy())
			told = true
		}
		select {
		case <-d.stopped:
			return
		case <-tick.C:
		}
	}
}

// busy says what keeps the daemon from restarting.
func (d *Daemon) busy() string {
	if d.sup.holding() {
		return "a printer's job event waits in memory"
	}
	return "the outbox is sending"
}

// restartNow stops every part and ends Run with ErrRestart.
func (d *Daemon) restartNow() {
	select {
	case d.restart <- struct{}{}:
	default: // a restart is already asked for
	}
}
