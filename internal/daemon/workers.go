package daemon

import (
	"context"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/outbox"
)

// WatcherSet is the printer watchers the daemon runs for a config
// (watcher.Set): one per followed printer, each named "printer/<serial>"
// with a fingerprint of that printer's settings.
type WatcherSet interface {
	Workers(cfg config.Config) []Worker
}

// NoWatchers is the WatcherSet of a daemon with no printer driver.
type NoWatchers struct{}

// Workers is none.
func (NoWatchers) Workers(config.Config) []Worker { return nil }

// listenerWorker holds the website's event stream open.
type listenerWorker struct {
	d     *Daemon
	fp    string
	token string // the digest of the token it was started for
}

func (w *listenerWorker) Name() string        { return ListenerName }
func (w *listenerWorker) Fingerprint() string { return w.fp }

func (w *listenerWorker) Run(ctx context.Context, report func(state, detail string)) error {
	d := w.d
	l := listen.New(d.o.Client, d.o.Store, d.o.Script, d.o.Version, d.o.Stderr)
	if d.o.Silence > 0 {
		l.Silence = d.o.Silence
	}
	if d.o.Wait != nil {
		l.Wait = d.o.Wait
	}
	if d.o.Launch != nil {
		l.Launch = d.o.Launch
	}
	l.OnTest = d.tested
	l.OnClient = d.setClientID
	l.OnRelease = d.release
	l.OnUpdate = d.remoteUpdate
	l.OnState = func(state, detail string) {
		report(state, detail)
		switch state {
		case listen.StateTokenRejected:
			d.reject(w.token)
		case listen.StateConnected:
			// The server took this token: a pause for it was a
			// passing 401. The hello's wake that follows sends the
			// outbox with it.
			d.accepted(w.token)
		}
	}
	l.Stream(ctx, d.wake)
	return nil
}

// outboxWorker runs the outbox loop with the daemon's settings: they give
// no token while that token is paused.
type outboxWorker struct{ d *Daemon }

func (w *outboxWorker) Name() string        { return OutboxName }
func (w *outboxWorker) Fingerprint() string { return "" }

func (w *outboxWorker) Run(ctx context.Context, report func(state, detail string)) error {
	d := w.d
	opts := d.o.Loop
	// The loop reads the settings, flushes with them, then reports the
	// flush, all on its own goroutine: used is the mark of the token the
	// flush being reported sent.
	var used string
	opts.Settings = func() (string, string) {
		server, token, mark := d.settings()
		used = mark
		return server, token
	}
	opts.Wake = d.wake
	opts.OnFlush = func(r outbox.FlushResult, next time.Time) {
		d.flushed(r, next, used)
		if r.Stopped != "" && r.Waiting > 0 {
			report("retrying", r.Stopped)
		} else {
			report("idle", "")
		}
	}
	report("running", "")
	d.o.Store.Loop(ctx, opts)
	return nil
}
