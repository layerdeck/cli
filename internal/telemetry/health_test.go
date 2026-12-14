package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/netx"
)

var t0 = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// at is t0 plus d.
func at(d time.Duration) time.Time { return t0.Add(d) }

func TestHealthGoesAtTheStartThenOnAChangeAfterTheDebounceAndAtTheHeartbeat(t *testing.T) {
	s := NewSchedule()
	ok := Outcome{Kind: Accepted}
	if !s.Due(at(0), "a") {
		t.Fatal("not due at the start")
	}
	s.Done(at(0), "a", ok)
	if s.Due(at(time.Second), "a") {
		t.Error("due again with nothing changed")
	}
	// A change waits Debounce from when it was first seen; what changes
	// meanwhile goes in the same report.
	if s.Due(at(time.Minute), "b") || s.Due(at(time.Minute+29*time.Second), "c") {
		t.Error("due before the debounce ran out")
	}
	if !s.Due(at(time.Minute+30*time.Second), "c") {
		t.Error("not due once the debounce ran out")
	}
	s.Done(at(time.Minute+30*time.Second), "c", ok)
	// A change that goes back before the debounce runs out sends nothing.
	if s.Due(at(2*time.Minute), "d") || s.Due(at(2*time.Minute+10*time.Second), "c") || s.Due(at(2*time.Minute+40*time.Second), "c") {
		t.Error("due for a change that went back")
	}
	// The heartbeat: Heartbeat after the last report.
	if s.Due(at(time.Minute+30*time.Second+Heartbeat-time.Second), "c") {
		t.Error("due before the heartbeat")
	}
	if !s.Due(at(time.Minute+30*time.Second+Heartbeat), "c") {
		t.Error("not due at the heartbeat")
	}
}

func TestA404StopsHealthUntilTheNextStart(t *testing.T) {
	s := NewSchedule()
	s.Done(at(0), "a", Outcome{Kind: TooOld, Status: 404})
	for _, d := range []time.Duration{time.Minute, time.Hour, 48 * time.Hour} {
		if s.Due(at(d), "b") {
			t.Fatalf("due %s after a 404", d)
		}
	}
	if !s.Gone() || !NewSchedule().Due(at(0), "a") {
		t.Error("a new start does not send again")
	}
}

func TestA429HoldsHealthForItsRetryAfter(t *testing.T) {
	s := NewSchedule()
	s.Done(at(0), "a", Outcome{Kind: Limited, Status: 429, RetryAfter: 10 * time.Minute})
	if s.Due(at(9*time.Minute), "a") {
		t.Error("due before Retry-After")
	}
	if !s.Due(at(10*time.Minute), "a") {
		t.Error("not due after Retry-After")
	}
}

// A network error is tried again at the next look after RetryEvery: one
// report at a time, never a pile of them.
func TestANetworkErrorIsTriedAgainLaterWithoutPilingUp(t *testing.T) {
	s := NewSchedule()
	tries := 0
	for d := time.Duration(0); d < 5*time.Minute; d += 5 * time.Second {
		if s.Due(at(d), fmt.Sprint("state", d/time.Minute)) {
			tries++
			s.Done(at(d), "x", Outcome{Kind: Unreachable})
		}
	}
	if tries != 5 {
		t.Errorf("%d tries in 5 minutes, want 5 (one a minute)", tries)
	}
	s.Done(at(5*time.Minute), "x", Outcome{Kind: Accepted})
	if s.Due(at(5*time.Minute+time.Second), "x") {
		t.Error("due right after it went")
	}
}

// fakeServer answers each POST with the status the test sets.
type fakeServer struct {
	mu     sync.Mutex
	status int
	header http.Header
	bodies []map[string]any
	auth   []string
	srv    *httptest.Server
}

func newServer(t *testing.T) *fakeServer {
	f := &fakeServer{status: http.StatusNoContent, header: http.Header{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.bodies = append(f.bodies, body)
		f.auth = append(f.auth, r.URL.Path+" "+r.Header.Get("Authorization"))
		for k, v := range f.header {
			w.Header()[k] = v
		}
		w.WriteHeader(f.status)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func TestPostSaysHowTheServerTookIt(t *testing.T) {
	f := newServer(t)
	client := api.NewClient("layerdeck/test", netx.Dial())
	h := Health{Version: "2.0.0-test", Problems: []string{}, Workers: []Worker{}}
	for _, c := range []struct {
		status     int
		retryAfter string
		want       Outcome
	}{
		{204, "", Outcome{Kind: Accepted, Status: 204}},
		{404, "", Outcome{Kind: TooOld, Status: 404}},
		{429, "120", Outcome{Kind: Limited, Status: 429, RetryAfter: 2 * time.Minute}},
		{429, "", Outcome{Kind: Limited, Status: 429, RetryAfter: time.Minute}},
		{403, "", Outcome{Kind: Refused, Status: 403}},
	} {
		f.mu.Lock()
		f.status, f.header = c.status, http.Header{}
		if c.retryAfter != "" {
			f.header.Set("Retry-After", c.retryAfter)
		}
		f.mu.Unlock()
		if got := Post(context.Background(), client, f.srv.URL, HealthPath, "tok", h); got != c.want {
			t.Errorf("HTTP %d: %+v, want %+v", c.status, got, c.want)
		}
	}
	if f.auth[0] != HealthPath+" Bearer tok" {
		t.Errorf("sent %q", f.auth[0])
	}
	f.srv.Close()
	if got := Post(context.Background(), client, f.srv.URL, HealthPath, "tok", h); got.Kind != Unreachable {
		t.Errorf("a closed server: %+v", got)
	}
}

func TestAHealthReportHoldsNoFreeText(t *testing.T) {
	dirty := Health{
		ClientID: "c1; rm -rf /",
		Version:  "2.0.0 built by jane@host",
		Problems: []string{"outbox_full", "the outbox is full (500 of 500)", "token_rejected", "not_linked", "/home/jane", "outbox_full"},
		Workers: []Worker{
			{Name: "printer", PrinterID: "01P00A123456789", State: "running"},
			{Name: "printer/01P00A123456789", State: "running"},
			{Name: "printer", PrinterID: "4b0c5a5e-1f3a-4c2b-9d1e-0a1b2c3d4e5f", State: "access_refused"},
			{Name: "listener", State: "failed", Restarts: 3, LastFailureAt: "yesterday at 192.168.1.5"},
			{Name: "outbox", State: "restarting", Restarts: 1, LastFailureAt: "2026-12-14T10:00:00Z"},
		},
		SentAt: "2026-12-14T10:05:00Z",
	}
	raw, err := json.Marshal(Clean(dirty))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range FreeText(raw) {
		t.Error(b)
	}
	got := Clean(dirty)
	if got.ClientID != "" || got.Version != "unknown" || fmt.Sprint(got.Problems) != "[outbox_full]" || len(got.Workers) != 3 ||
		got.Workers[0].PrinterID != "" || got.Workers[1].LastFailureAt != "" {
		t.Errorf("cleaned %+v", got)
	}
	// The guard itself sees free text.
	for _, bad := range []string{`{"message":"boom"}`, `{"problems":["a b"]}`, `{"workers":[{"name":"printer","host":"x"}]}`} {
		if len(FreeText([]byte(bad))) == 0 {
			t.Errorf("the guard let %s through", bad)
		}
	}
}

func TestTheBodyStaysUnderTheCaps(t *testing.T) {
	h := Health{Version: "2.0.0-test", SentAt: "2026-12-14T10:05:00Z"}
	for i := range 100 {
		h.Problems = append(h.Problems, fmt.Sprintf("problem_%d", i))
		h.Workers = append(h.Workers, Worker{Name: "printer", PrinterID: "4b0c5a5e-1f3a-4c2b-9d1e-0a1b2c3d4e5f", State: "running", Restarts: 1 << 30, LastFailureAt: "2026-12-14T10:00:00Z"})
	}
	c := Clean(h)
	raw, _ := json.Marshal(c)
	if len(c.Problems) != MaxProblems || len(c.Workers) != MaxWorkers || len(raw) > MaxHealthBytes {
		t.Errorf("%d problems, %d workers, %d bytes", len(c.Problems), len(c.Workers), len(raw))
	}
	cr := Crash{Version: "v", Worker: "w", Kind: "panic"}
	for range 200 {
		cr.Frames = append(cr.Frames, Frame{Func: string(make([]byte, 0)) + fmt.Sprintf("%0200d", 1), File: fmt.Sprintf("%0200d", 2), Line: 1})
	}
	fit := Fit(cr)
	raw, _ = json.Marshal(fit)
	if len(fit.Frames) > MaxFrames || len(raw) > MaxCrashBytes {
		t.Errorf("%d frames, %d bytes", len(fit.Frames), len(raw))
	}
}

func TestCrashesGoOldestFirstAndStayWhenTheServerCannotTakeThem(t *testing.T) {
	f := newServer(t)
	client := api.NewClient("layerdeck/test", netx.Dial())
	q := Queue{Path: t.TempDir() + "/" + QueueName}
	for i := range 3 {
		if _, err := q.Record(crash("ams", i), at(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.status = 429
	f.mu.Unlock()
	if o := SendCrashes(context.Background(), client, f.srv.URL, "tok", "c1", q); o.Kind != Limited || len(q.Pending()) != 3 || len(f.bodies) != 1 {
		t.Fatalf("429: %+v, %d waiting, %d sent", o, len(q.Pending()), len(f.bodies))
	}
	f.mu.Lock()
	f.status = 204
	f.mu.Unlock()
	if o := SendCrashes(context.Background(), client, f.srv.URL, "tok", "c1", q); o.Kind != Accepted || len(q.Pending()) != 0 {
		t.Fatalf("204: %+v, %d waiting", o, len(q.Pending()))
	}
	if b := f.bodies[1]; b["client_id"] != "c1" || b["worker"] != "ams" || b["kind"] != "panic" {
		t.Errorf("sent %v", b)
	}
	if f.auth[1] != CrashesPath+" Bearer tok" {
		t.Errorf("sent to %q", f.auth[1])
	}
}
