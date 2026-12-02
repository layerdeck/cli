package outbox

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

// fast: nothing happens on a timer except LockedRetry, so every flush the
// tests see was caused by what they did.
func fast(settings func() (string, string), wake <-chan struct{}) LoopOptions {
	return LoopOptions{Settings: settings, Wake: wake, Every: time.Hour, RetryFirst: time.Hour,
		MaxBackoff: time.Hour, Poll: 20 * time.Millisecond, LockedRetry: 200 * time.Millisecond, FlushWait: 50 * time.Millisecond}
}

// loopRun runs Loop until the test ends and hands over each flush's
// result as it happens.
func loopRun(t *testing.T, s *Store, o LoopOptions) <-chan FlushResult {
	t.Helper()
	results := make(chan FlushResult, 100)
	o.onFlush = func(r FlushResult) {
		select {
		case results <- r:
		default:
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Loop(ctx, o)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return results
}

func nextFlush(t *testing.T, results <-chan FlushResult, what string) FlushResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(2 * time.Second):
		t.Fatalf("no flush for %s within 2 s", what)
	}
	return FlushResult{}
}

func TestTheLoopSendsAfterARelink(t *testing.T) {
	srv := newServer(t, 0, answer{status: 401, body: "{}"})
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	var token atomic.Value
	token.Store("revoked")
	results := loopRun(t, s, fast(func() (string, string) { return srv.url, token.Load().(string) }, nil))
	if r := nextFlush(t, results, "the first try"); !strings.HasPrefix(r.Stopped, "the token was refused") {
		t.Fatalf("first flush %+v", r)
	}
	token.Store("relinked") // the next look at the settings flushes at once
	if r := nextFlush(t, results, "the send after the relink"); len(r.Sent) != 1 {
		t.Fatalf("after the relink %+v", r)
	}
	if r := srv.reqs(); len(r) != 2 || r[0].Auth != "Bearer revoked" || r[1].Auth != "Bearer relinked" {
		t.Errorf("requests %+v", r)
	}
}

// Another process holding the outbox is not a failure: the loop waits
// FlushWait for it, then looks again after LockedRetry, not after the
// failure backoff (an hour here).
func TestTheLoopLooksAgainSoonAfterAnotherProcessHadTheOutbox(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	held, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	results := loopRun(t, s, fast(func() (string, string) { return srv.url, "tok" }, nil))
	if r := nextFlush(t, results, "the first try, under the other process's lock"); !r.Locked {
		t.Fatalf("first flush %+v", r)
	}
	if r := nextFlush(t, results, "the look again after LockedRetry"); !r.Locked {
		t.Fatalf("second flush %+v", r)
	}
	if len(srv.reqs()) != 0 {
		t.Fatal("sent while another process held the outbox")
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	for {
		r := nextFlush(t, results, "the send after the lock was let go")
		if len(r.Sent) == 1 {
			break
		}
	}
	if s.Count() != 0 || len(srv.reqs()) != 1 {
		t.Errorf("%d left, %d requests", s.Count(), len(srv.reqs()))
	}
}

func TestAWakeSendsWithoutWaitingForTheNextRound(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	wake := make(chan struct{}, 1)
	results := loopRun(t, s, fast(func() (string, string) { return srv.url, "tok" }, wake))
	nextFlush(t, results, "the first, empty, round")
	s.put(t, "print", "a", srv.url, "")
	wake <- struct{}{}
	if r := nextFlush(t, results, "the woken send"); len(r.Sent) != 1 || s.Count() != 0 {
		t.Errorf("woken flush %+v, %d left", r, s.Count())
	}
}

// fakeClock is the loop's controlled clock: it moves only when the test
// sets it, so a retry's earliest and latest moments can be asserted.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// noFlush fails when a flush comes within d of real time: about ten looks
// at the clock with fast's 20 ms Poll.
func noFlush(t *testing.T, results <-chan FlushResult, d time.Duration, what string) {
	t.Helper()
	select {
	case r := <-results:
		t.Fatalf("a flush came %s: %+v", what, r)
	case <-time.After(d):
	}
}

// soonFlush is nextFlush with a tight bound: once the clock reaches the
// retry, the next look at the settings (Poll, 20 ms) flushes.
func soonFlush(t *testing.T, results <-chan FlushResult, what string) FlushResult {
	t.Helper()
	select {
	case r := <-results:
		return r
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("no flush for %s within 500 ms of the clock reaching it", what)
	}
	return FlushResult{}
}

// A failed flush is retried after RetryFirst, then after twice that: not a
// moment before (an immediate retry fails here) and not later than the
// next look at the clock.
func TestTheLoopRetriesNoSoonerAndNoLaterThanItsBackoff(t *testing.T) {
	srv := newServer(t, 0, answer{status: 401, body: "{}"}, answer{status: 401, body: "{}"})
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: start}
	o := fast(func() (string, string) { return srv.url, "tok" }, nil)
	o.RetryFirst, o.now = time.Minute, clock.now
	results := loopRun(t, s, o)
	if r := nextFlush(t, results, "the first try"); r.Stopped == "" {
		t.Fatalf("first flush %+v", r)
	}
	for _, retry := range []time.Duration{time.Minute, 3 * time.Minute} { // 1 min, then 2 min after it
		clock.set(start.Add(retry - time.Second))
		noFlush(t, results, 200*time.Millisecond, "a second before the retry")
		clock.set(start.Add(retry))
		soonFlush(t, results, "the retry")
	}
	if r := srv.reqs(); len(r) != 3 || s.Count() != 0 {
		t.Errorf("%d requests, %d left", len(r), s.Count())
	}
}

// Another process holding the outbox is looked at again after LockedRetry
// on the loop's clock, not at once and not after the failure backoff.
func TestTheLoopLooksAgainExactlyAfterLockedRetry(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	held, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{t: start}
	o := fast(func() (string, string) { return srv.url, "tok" }, nil)
	o.LockedRetry, o.now = 15*time.Second, clock.now
	results := loopRun(t, s, o)
	if r := nextFlush(t, results, "the first try"); !r.Locked {
		t.Fatalf("first flush %+v", r)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	clock.set(start.Add(15*time.Second - time.Millisecond))
	noFlush(t, results, 200*time.Millisecond, "before LockedRetry")
	clock.set(start.Add(15 * time.Second))
	if r := soonFlush(t, results, "the look after LockedRetry"); len(r.Sent) != 1 {
		t.Errorf("after LockedRetry %+v", r)
	}
}
