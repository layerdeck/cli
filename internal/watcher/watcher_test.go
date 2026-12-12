package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// fakeDriver hands out sessions the test feeds by hand.
type fakeDriver struct {
	mu       sync.Mutex
	connects int
	errs     []error // returned by the next Connects, in order
	sessions chan *fakeSession
}

func newFakeDriver() *fakeDriver { return &fakeDriver{sessions: make(chan *fakeSession, 4)} }

func (d *fakeDriver) Family() string { return "fake" }
func (d *fakeDriver) Discover(context.Context, time.Duration) ([]driver.Found, error) {
	return nil, nil
}
func (d *fakeDriver) Checks(context.Context, driver.Printer) []driver.Check { return nil }

func (d *fakeDriver) Connect(_ context.Context, p driver.Printer) (driver.Session, error) {
	d.mu.Lock()
	d.connects++
	if len(d.errs) > 0 {
		err := d.errs[0]
		d.errs = d.errs[1:]
		d.mu.Unlock()
		return nil, err
	}
	d.mu.Unlock()
	if p.Address == "" {
		return nil, driver.ErrNoAddress
	}
	s := &fakeSession{events: make(chan driver.Event, 16)}
	d.sessions <- s
	return s, nil
}

func (d *fakeDriver) connected() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.connects
}

type fakeSession struct {
	events chan driver.Event
	once   sync.Once
	mu     sync.Mutex
	err    error
}

func (s *fakeSession) Events() <-chan driver.Event { return s.events }
func (s *fakeSession) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
func (s *fakeSession) Close() error {
	s.once.Do(func() { close(s.events) })
	return nil
}

// end closes the session with err, as a driver does when it ends.
func (s *fakeSession) end(err error) {
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	_ = s.Close()
}

// clock is a test clock.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// api is a fake Layerdeck server that records each request.
type server struct {
	*httptest.Server
	mu       sync.Mutex
	requests []request
	answer   func(r request) (int, string)
}

type request struct {
	Method, Path, Token string
	Body                map[string]any
}

func newServer(t *testing.T) *server {
	s := &server{answer: func(request) (int, string) { return http.StatusOK, `{}` }}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := request{Method: r.Method, Path: r.URL.EscapedPath(), Token: r.Header.Get("Authorization")}
		_ = json.Unmarshal(raw, &req.Body)
		s.mu.Lock()
		s.requests = append(s.requests, req)
		answer := s.answer
		s.mu.Unlock()
		status, body := answer(req)
		if status == http.StatusTooManyRequests {
			w.Header().Set("Retry-After", "120")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *server) seen(method, suffix string) []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []request
	for _, r := range s.requests {
		if r.Method == method && strings.HasSuffix(r.Path, suffix) {
			out = append(out, r)
		}
	}
	return out
}

func (s *server) setAnswer(f func(r request) (int, string)) {
	s.mu.Lock()
	s.answer = f
	s.mu.Unlock()
}

const printerID = "9a6cc51e-737d-40df-b80c-cf984240512e"

type rig struct {
	t      *testing.T
	drv    *fakeDriver
	srv    *server
	clock  *clock
	store  *outbox.Store
	w      *Watcher
	wakes  chan struct{}
	states chan [2]string
	cancel context.CancelFunc
	done   chan error
}

func newRig(t *testing.T, p config.Printer) *rig {
	t.Helper()
	srv := newServer(t)
	client := api.NewClient("layerdeck/test", netx.Dial())
	r := &rig{
		t: t, drv: newFakeDriver(), srv: srv, clock: &clock{now: time.Unix(1764500000, 0).UTC()},
		store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client),
		wakes: make(chan struct{}, 16), states: make(chan [2]string, 16),
	}
	r.w = New(r.drv, p, Deps{
		Client: client, Store: r.store,
		Settings: func() (string, string) { return srv.URL, "tok" },
		Wake:     func() { r.wakes <- struct{}{} },
		Now:      r.clock.Now, Host: "bench", Instance: "run1",
	})
	r.w.tick = 10 * time.Millisecond
	return r
}

func printerConfig() config.Printer {
	return config.Printer{Serial: "01P00A000000001", PrinterID: printerID, IP: "192.168.1.110", AccessCode: "12345678",
		CertSHA256: strings.Repeat("ab", 32)}
}

func (r *rig) run() {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel, r.done = cancel, make(chan error, 1)
	go func() {
		r.done <- r.w.Run(ctx, func(state, detail string) { r.states <- [2]string{state, detail} })
	}()
	r.t.Cleanup(func() { _ = r.stop() })
}

func (r *rig) stop() error {
	if r.cancel == nil {
		return nil
	}
	r.cancel()
	r.cancel = nil
	select {
	case err := <-r.done:
		return err
	case <-time.After(5 * time.Second):
		r.t.Fatal("Run did not return after cancel")
	}
	return nil
}

func (r *rig) session() *fakeSession {
	r.t.Helper()
	select {
	case s := <-r.drv.sessions:
		return s
	case <-time.After(5 * time.Second):
		r.t.Fatal("no Connect")
	}
	return nil
}

func (r *rig) state(want string) string {
	r.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case s := <-r.states:
			if s[0] == want {
				return s[1]
			}
		case <-deadline:
			r.t.Fatalf("no state %q", want)
		}
	}
}

// eventually waits for cond, which reads what the watcher did.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

func intp(n int) *int { return &n }

func trays(states ...driver.TrayState) driver.TrayReport {
	r := driver.TrayReport{Complete: true}
	for i, s := range states {
		t := driver.Tray{Slot: i, AMSModel: "AMS 2 Pro", State: s}
		if s == driver.TrayLoaded {
			t.Filament = &driver.Filament{Material: "PLA"}
		}
		r.Trays = append(r.Trays, t)
	}
	return r
}

func TestASnapshotIsSyncedAtOnce(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	r.state(StateConnected)
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayEmpty)}
	eventually(t, "a tray report", func() bool { return len(r.srv.seen("POST", "/v1/printers/"+printerID+"/ams")) == 1 })
	got := r.srv.seen("POST", "/ams")[0]
	if got.Token != "Bearer tok" || got.Body["complete"] != true || got.Body["observed_at"] != "2025-11-30T10:53:20Z" {
		t.Fatalf("report = %+v", got)
	}
	if bridge, _ := got.Body["bridge"].(map[string]any); bridge["host"] != "bench" || bridge["instance"] != "run1" {
		t.Fatalf("bridge = %v", got.Body["bridge"])
	}
	list, _ := got.Body["trays"].([]any)
	first, _ := list[0].(map[string]any)
	if len(list) != 2 || first["material"] != "PLA" || first["reloaded"] != false {
		t.Fatalf("trays = %v", list)
	}
}

func TestATrayChangeIsSyncedAfterItSettles(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayLoaded)}
	eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })

	s.events <- driver.Event{At: r.clock.Now(), TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayEmpty)}
	r.clock.add(10 * time.Second)
	s.events <- driver.Event{At: r.clock.Now(), TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayLoaded)}
	r.clock.add(19 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("POST", "/ams")); n != 1 {
		t.Fatalf("%d syncs before the change settled for 20 s", n)
	}
	r.clock.add(time.Second)
	eventually(t, "the settled sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })
	list, _ := r.srv.seen("POST", "/ams")[1].Body["trays"].([]any)
	second, _ := list[1].(map[string]any)
	if second["reloaded"] != true {
		t.Fatalf("slot 1 was emptied and loaded again since the last sync: %v", second)
	}
}

func TestTraysAreSyncedEveryFiveMinutes(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	r.clock.add(5 * time.Minute)
	eventually(t, "the heartbeat sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })
}

func TestAJobStartIsSavedInTheOutboxFirst(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	job := driver.Job{Phase: driver.PhaseRunning, Key: "612345678", Name: "Cube", StartedAt: time.Unix(1764324000, 0), Percent: intp(1)}
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded), Job: job}
	select {
	case <-r.wakes:
	case <-time.After(5 * time.Second):
		t.Fatal("the outbox was not woken")
	}
	files := r.store.Files()
	if len(files) != 1 {
		t.Fatalf("outbox = %v", files)
	}
	item, err := outbox.ReadItem(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if item.Kind != "event" || item.Key != printerID+"/612345678/started" || item.Group != printerID+"/612345678" ||
		item.Path != "/v1/printers/"+printerID+"/print-events" || item.Label != "Cube started" {
		t.Fatalf("item = %+v", item)
	}
	var body JobEvent
	if err := json.Unmarshal(item.Body, &body); err != nil || body.StartedAt != "2025-11-28T10:00:00Z" {
		t.Fatalf("body = %s (%v)", item.Body, err)
	}
	if len(r.srv.seen("POST", "/print-events")) != 0 {
		t.Fatal("the watcher sent a saved event itself; the outbox sends it")
	}
}

func TestAnEventTheOutboxCannotTakeIsSentDirectly(t *testing.T) {
	r := newRig(t, printerConfig())
	blocker := filepath.Join(t.TempDir(), "file")
	if err := writeFile(blocker); err != nil {
		t.Fatal(err)
	}
	r.store.Dir = filepath.Join(blocker, "outbox") // a folder inside a file: Put fails
	r.run()
	s := r.session()
	job := driver.Job{Phase: driver.PhaseRunning, Key: "7", StartedAt: r.clock.Now(), Percent: intp(1)}
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, Trays: trays(driver.TrayLoaded), Job: job}
	eventually(t, "the event sent from memory", func() bool { return len(r.srv.seen("POST", "/print-events")) == 1 })
	if r.srv.seen("POST", "/print-events")[0].Body["state"] != "started" {
		t.Fatal("not the start event")
	}
}

func TestProgressIsPacedAndWaitsForTheStartEvent(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	at := func(percent, layer int) driver.Event {
		return driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: driver.Job{
			Phase: driver.PhaseRunning, Key: "job/1", StartedAt: r.clock.Now(), Percent: intp(percent), Layer: intp(layer),
			TotalLayers: intp(0), RemainingMin: intp(30),
		}}
	}
	first := at(10, 5)
	first.Snapshot = true
	s.events <- first
	progress := "/v1/printers/" + printerID + "/jobs/job%2F1/progress"
	eventually(t, "the first progress", func() bool { return len(r.srv.seen("PUT", progress)) == 1 })
	body := r.srv.seen("PUT", progress)[0].Body
	if body["percent"] != float64(10) || body["layer"] != float64(5) || body["remaining_min"] != float64(30) {
		t.Fatalf("progress = %v", body)
	}
	if _, ok := body["total_layers"]; ok {
		t.Fatal("0 total layers means not known, and is left out")
	}
	s.events <- at(11, 6)
	r.clock.add(19 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("PUT", progress)); n != 1 {
		t.Fatalf("%d progress reports within 20 s", n)
	}
	r.clock.add(time.Second)
	eventually(t, "the second progress", func() bool { return len(r.srv.seen("PUT", progress)) == 2 })

	// Nothing changed: the next report is the keepalive, 60 s on.
	r.clock.add(30 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("PUT", progress)); n != 2 {
		t.Fatalf("%d progress reports with nothing changed", n)
	}
	r.clock.add(30 * time.Second)
	eventually(t, "the keepalive", func() bool { return len(r.srv.seen("PUT", progress)) == 3 })
}

func TestA409EndsAJobsProgressAndA429HoldsIt(t *testing.T) {
	r := newRig(t, printerConfig())
	r.srv.setAnswer(func(q request) (int, string) {
		if q.Method == "PUT" && strings.Contains(q.Path, "/jobs/a/") {
			return http.StatusConflict, `{}`
		}
		if q.Method == "PUT" {
			return http.StatusTooManyRequests, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	s := r.session()
	job := func(key string, percent int) driver.Event {
		return driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: driver.Job{
			Phase: driver.PhaseRunning, Key: key, StartedAt: r.clock.Now(), Percent: intp(percent),
		}}
	}
	first := job("a", 1)
	first.Snapshot = true
	s.events <- first
	eventually(t, "a's first progress", func() bool { return len(r.srv.seen("PUT", "/jobs/a/progress")) == 1 })
	time.Sleep(50 * time.Millisecond)
	r.clock.add(2 * time.Minute)
	s.events <- job("a", 50)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("PUT", "/jobs/a/progress")); n != 1 {
		t.Fatalf("%d reports of a job the server ended", n)
	}

	s.events <- job("b", 1)
	eventually(t, "b's first progress", func() bool { return len(r.srv.seen("PUT", "/jobs/b/progress")) == 1 })
	time.Sleep(50 * time.Millisecond)
	r.clock.add(90 * time.Second) // within Retry-After: 120
	s.events <- job("b", 2)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("PUT", "/jobs/b/progress")); n != 1 {
		t.Fatalf("%d reports during Retry-After", n)
	}
	r.clock.add(31 * time.Second)
	s.events <- job("b", 3)
	eventually(t, "b's progress after Retry-After", func() bool { return len(r.srv.seen("PUT", "/jobs/b/progress")) == 2 })
}

func TestAProblemOnlyAPersonCanFixWaitsForASettingsChange(t *testing.T) {
	for _, c := range []struct {
		err   error
		state string
		fix   string
	}{
		{&driver.TrustError{Err: driver.ErrNotTrusted, Presented: "abc123"}, StateNotTrusted, "ams --serial 01P00A000000001 --trust-new-cert abc123"},
		{&driver.TrustError{Err: driver.ErrCertificateChanged, Presented: "abc123"}, StateCertificateChanged, "ams --serial 01P00A000000001 --repin"},
		{driver.ErrAccessRefused, StateAccessRefused, `"access_code_file": "FILE"`},
	} {
		t.Run(c.state, func(t *testing.T) {
			r := newRig(t, printerConfig())
			r.drv.errs = []error{c.err}
			r.run()
			detail := r.state(c.state)
			if !strings.Contains(detail, c.fix) || strings.Contains(detail, "12345678") {
				t.Fatalf("detail = %q, want the fix %q and never the access code", detail, c.fix)
			}
			time.Sleep(50 * time.Millisecond)
			if n := r.drv.connected(); n != 1 {
				t.Fatalf("%d connects: it must wait, not retry", n)
			}
			if err := r.stop(); err != nil {
				t.Fatalf("Run = %v after cancel", err)
			}
		})
	}
	t.Run(StateNoAddress, func(t *testing.T) {
		p := printerConfig()
		p.IP = ""
		r := newRig(t, p)
		r.run()
		if detail := r.state(StateNoAddress); !strings.Contains(detail, `"ip": "ADDRESS"`) || !strings.Contains(detail, config.Path()) {
			t.Fatalf("detail = %q", detail)
		}
	})
}

func TestAFailedConnectionReturnsItsError(t *testing.T) {
	r := newRig(t, printerConfig())
	want := errors.New("dial tcp 192.168.1.110:8883: connection refused")
	r.drv.errs = []error{want}
	r.run()
	select {
	case err := <-r.done:
		if !errors.Is(err, want) {
			t.Fatalf("Run = %v", err)
		}
		r.cancel = nil
	case <-time.After(5 * time.Second):
		t.Fatal("Run kept going after a failed connection; the daemon's backoff retries")
	}
}

func TestAFreshFullReportReconnectsAtOnce(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	r.session().end(driver.ErrResnapshot)
	r.session()
	if n := r.drv.connected(); n != 2 {
		t.Fatalf("%d connects", n)
	}
}

func TestAnArchivedPrinterStops(t *testing.T) {
	r := newRig(t, printerConfig())
	r.srv.setAnswer(func(q request) (int, string) {
		if strings.HasSuffix(q.Path, "/ams") {
			return http.StatusGone, `{"detail":"archived"}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	r.session().events <- driver.Event{At: r.clock.Now(), Snapshot: true, Trays: trays(driver.TrayLoaded)}
	if detail := r.state(StateArchived); !strings.Contains(detail, "archived on the website") {
		t.Fatalf("detail = %q", detail)
	}
	if n := r.drv.connected(); n != 1 {
		t.Fatalf("%d connects to an archived printer", n)
	}
}

func TestNameAndFingerprint(t *testing.T) {
	p := printerConfig()
	w := New(newFakeDriver(), p, Deps{})
	if w.Name() != "printer/01P00A000000001" {
		t.Fatalf("Name = %q", w.Name())
	}
	same := New(newFakeDriver(), p, Deps{})
	moved := p
	moved.IP = "192.168.1.111"
	if w.Fingerprint() != same.Fingerprint() || w.Fingerprint() == New(newFakeDriver(), moved, Deps{}).Fingerprint() {
		t.Fatal("the fingerprint follows the printer's settings")
	}
	if strings.Contains(w.Fingerprint(), p.AccessCode) {
		t.Fatal("the fingerprint shows the access code")
	}
}

func writeFile(path string) error { return os.WriteFile(path, []byte("x"), 0o600) }

func TestEachRunHasItsOwnInstance(t *testing.T) {
	a, b := NewInstance(), NewInstance()
	if len(a) != 12 || a == b || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("instances %q and %q", a, b)
	}
}
