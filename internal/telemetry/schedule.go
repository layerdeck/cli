package telemetry

import "time"

// The health report's timings.
const (
	// Debounce is how long a change of health waits before it is sent:
	// what changes meanwhile goes in the same report.
	Debounce = 30 * time.Second
	// Heartbeat is the longest time between two reports.
	Heartbeat = 15 * time.Minute
	// RetryEvery is the wait after a report that reached no server: one
	// report at a time, never a pile.
	RetryEvery = time.Minute
)

// Schedule decides when the daemon sends its health: at once at the
// start, Debounce after the first change since the last report sent, and
// Heartbeat after the last report sent. A 404 stops it until the daemon
// starts again, a 429 holds it for its Retry-After, and a failed send
// that reached no server holds it for RetryEvery, one the server refused
// for a Heartbeat. It reads no clock: each call is given now.
type Schedule struct {
	Debounce, Heartbeat, Retry time.Duration

	sent    bool      // a report was accepted
	last    string    // the fingerprint accepted last
	lastAt  time.Time // when a report was last accepted
	changed time.Time // when health first differed from last; zero for no change
	hold    time.Time // nothing is sent before
	gone    bool      // the server answered 404
}

// NewSchedule is the daemon's schedule.
func NewSchedule() *Schedule {
	return &Schedule{Debounce: Debounce, Heartbeat: Heartbeat, Retry: RetryEvery}
}

// Due reports whether a report with fingerprint fp should be sent at now.
func (s *Schedule) Due(now time.Time, fp string) bool {
	if s.gone || now.Before(s.hold) {
		if !s.gone && s.sent && fp != s.last && s.changed.IsZero() {
			s.changed = now
		}
		return false
	}
	if !s.sent {
		return true
	}
	if fp == s.last {
		s.changed = time.Time{}
	} else if s.changed.IsZero() {
		s.changed = now
	}
	if !s.changed.IsZero() && !now.Before(s.changed.Add(s.Debounce)) {
		return true
	}
	return !now.Before(s.lastAt.Add(s.Heartbeat))
}

// Open says whether the server takes a report at now: not after a 404,
// nor within a hold. A report sent at once (an update's state changed)
// asks it instead of Due.
func (s *Schedule) Open(now time.Time) bool { return !s.gone && !now.Before(s.hold) }

// Done records how the report with fingerprint fp, sent at now, went.
func (s *Schedule) Done(now time.Time, fp string, o Outcome) {
	switch o.Kind {
	case Accepted:
		s.sent, s.last, s.lastAt, s.changed = true, fp, now, time.Time{}
	case TooOld:
		s.gone = true
	case Limited:
		s.hold = now.Add(o.RetryAfter)
	case Refused:
		// A 4xx (a token without the route, a body it will not take)
		// is not tried again before the next heartbeat.
		s.hold = now.Add(s.Heartbeat)
	default:
		s.hold = now.Add(s.Retry)
	}
}

// Gone reports whether the server said it does not take health reports.
func (s *Schedule) Gone() bool { return s.gone }
