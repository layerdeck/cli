package outbox

import (
	"context"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/telemetry"
)

// LoopOptions: Settings is read afresh every Poll, so a relink takes effect
// at once. Wake asks for a flush now (the stream reconnected). Zero
// durations take Python's values.
type LoopOptions struct {
	Settings    func() (server, token string)
	Wake        <-chan struct{}
	Every       time.Duration // between flushes while all is well (300 s)
	RetryFirst  time.Duration // before the first retry after a failed flush; doubles (60 s)
	MaxBackoff  time.Duration // (1800 s)
	Poll        time.Duration // between looks at the settings (5 s)
	LockedRetry time.Duration // when another process held the outbox (15 s)
	FlushWait   time.Duration // how long one flush waits for another process's flush (5 s)
	// OnFlush, when set, gets each flush's result and when the loop tries
	// next: the daemon's status and its pause on a refused token read it.
	OnFlush func(r FlushResult, next time.Time)

	onFlush func(FlushResult) // tests: each flush's result
	now     func() time.Time  // tests: a controlled clock (time.Now when nil)
}

func orDefault(d, def time.Duration) time.Duration {
	if d == 0 {
		return def
	}
	return d
}

func (s *Store) flushSafely(ctx context.Context, o FlushOptions) (r FlushResult) {
	defer func() {
		// The flusher must outlive any one bad item. The value is logged
		// only when the Go runtime raised it: any other could hold part of
		// a request.
		if p := recover(); p != nil {
			telemetry.Capture("outbox", p)
			logx.Errorf("%v; the next try sends them again", logx.Recovered("sending saved items", p))
			r = FlushResult{Waiting: 1, Stopped: "error"}
		}
	}()
	return s.Flush(ctx, o)
}

// Loop is outbox_loop: a background process's flusher. It flushes at
// start, when woken, when the token changes (a relink), every Every, and
// after a failure with a backoff from RetryFirst up to MaxBackoff. When
// another process holds the outbox it looks again after LockedRetry. It
// returns when ctx ends.
func (s *Store) Loop(ctx context.Context, o LoopOptions) {
	o.Every = orDefault(o.Every, 300*time.Second)
	o.RetryFirst = orDefault(o.RetryFirst, 60*time.Second)
	o.MaxBackoff = orDefault(o.MaxBackoff, 1800*time.Second)
	o.Poll = orDefault(o.Poll, 5*time.Second)
	o.LockedRetry = orDefault(o.LockedRetry, 15*time.Second)
	o.FlushWait = orDefault(o.FlushWait, 5*time.Second)
	if o.now == nil {
		o.now = time.Now
	}
	delay := o.RetryFirst
	due := o.now()
	token, first := "", true
	for ctx.Err() == nil {
		now := o.now()
		server, current := o.Settings()
		if first || current != token {
			token, due, first = current, now, false
		}
		if !now.Before(due) {
			r := s.flushSafely(ctx, FlushOptions{Server: server, Token: current, Wait: o.FlushWait})
			switch {
			case r.Locked: // another process is sending: not a failure, look again soon
				due = now.Add(o.LockedRetry)
			case r.Stopped != "" && r.Waiting > 0:
				due = now.Add(max(delay, r.RetryAfter))
				delay = min(delay*2, o.MaxBackoff)
				logx.Infof("%d saved items wait (%s); next try in %.0f s", r.Waiting, r.Stopped, due.Sub(now).Seconds())
			default:
				delay, due = o.RetryFirst, now.Add(o.Every)
			}
			if o.onFlush != nil {
				o.onFlush(r)
			}
			if o.OnFlush != nil {
				o.OnFlush(r, due)
			}
		}
		timer := time.NewTimer(min(o.Poll, max(50*time.Millisecond, due.Sub(o.now()))))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-o.Wake: // a nil channel never fires
			timer.Stop()
			due = o.now()
		case <-timer.C:
		}
	}
}
