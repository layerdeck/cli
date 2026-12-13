package ams

import (
	"context"
	"errors"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
)

// pauseLease is how long a pause lasts unless it is renewed: a command that
// crashed holds a printer no longer than this.
const pauseLease = 300 * time.Second

// pause asks a running daemon to stop following printer serial for lease,
// renews the lease every third of it while the command runs, and returns
// what ends the pause. The lease is this run's own: another command's
// pause or resume does not touch it. With no daemon nothing is asked; a
// daemon that cannot step aside is noted, and the command goes on.
func (r *runner) pause(ctx context.Context, serial string, lease time.Duration) (release func()) {
	if r.env.Socket == "" {
		return func() {}
	}
	seconds := int(lease / time.Second)
	id, err := control.Pause(ctx, r.env.Dial, r.env.Socket, control.PauseTimeout, serial, seconds, "")
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		return func() {}
	case err != nil:
		r.say("%s: the running daemon did not step aside (%v); if the printer refuses the connection, try again in a minute", serial, err)
		if id == "" {
			return func() {}
		}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		renew := time.NewTicker(lease / 3)
		defer renew.Stop()
		for {
			select {
			case <-stop:
				return
			case <-renew.C:
				if _, err := control.Pause(context.Background(), r.env.Dial, r.env.Socket, control.PauseTimeout, serial, seconds, id); err != nil {
					logx.Warnf("%s: the pause could not be renewed (%v)", serial, err)
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		// A fresh context: Ctrl-C has ended ctx, and the daemon must still
		// follow the printer again at once.
		if err := control.Resume(context.Background(), r.env.Dial, r.env.Socket, control.CallTimeout, serial, id); err != nil &&
			!errors.Is(err, control.ErrNoDaemon) {
			logx.Warnf("%s: the daemon was not told to follow the printer again (%v); it does when the pause ends", serial, err)
		}
	}
}

// reloadDaemon asks a running daemon to read the config now: a pin or an
// entry this command saved.
func (r *runner) reloadDaemon(ctx context.Context) {
	if r.env.Socket == "" {
		return
	}
	if err := control.Reload(ctx, r.env.Dial, r.env.Socket, control.CallTimeout); err != nil && !errors.Is(err, control.ErrNoDaemon) {
		logx.Warnf("the daemon was not asked to read the config again (%v); it does within seconds", err)
	}
}
