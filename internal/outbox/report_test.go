package outbox

import (
	"context"
	"testing"
	"time"
)

func TestTheLoopReportsEachFlushAndWhenItTriesNext(t *testing.T) {
	srv := newServer(t, 0, answer{status: 401, body: "{}"})
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	type report struct {
		r    FlushResult
		next time.Time
	}
	reports := make(chan report, 10)
	o := fast(func() (string, string) { return srv.url, "revoked" }, nil)
	o.OnFlush = func(r FlushResult, next time.Time) { reports <- report{r, next} }
	loopRun(t, s, o)
	select {
	case got := <-reports:
		if !got.r.TokenRejected || got.r.Waiting != 1 {
			t.Errorf("result %+v", got.r)
		}
		// fast() retries after an hour.
		if wait := time.Until(got.next); wait < 50*time.Minute || wait > time.Hour {
			t.Errorf("next try in %s, want about an hour", wait)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no report within 2 s")
	}
}

// A 403 may refuse one printer's item, not the token: only a 401 says the
// token itself is no longer accepted.
func TestOnlyA401MarksTheTokenRejected(t *testing.T) {
	for status, want := range map[int]bool{401: true, 403: false, 503: false} {
		srv := newServer(t, 0, answer{status: status, body: "{}"}, answer{status: status, body: "{}"})
		s, _ := newStore(t)
		s.put(t, "print", "a", srv.url, "")
		r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
		if r.TokenRejected != want {
			t.Errorf("%d: TokenRejected %v, want %v (%+v)", status, r.TokenRejected, want, r)
		}
	}
}
