package watcher

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// fakeDriver hands out sessions the test feeds by hand.
type fakeDriver struct {
	mu       sync.Mutex
	connects int
	errs     []error // returned by the next Connects, in order
	refuse   string  // an access code the printer refuses
	sessions chan *fakeSession
	// preview, when set, makes each session a driver.Previewer that
	// answers with it.
	preview func(ctx context.Context, job driver.Job) (driver.Preview, error)
	// at, when set, is the error of a Connect to each address (nil: the
	// printer answers there). tried is every address Connect was given.
	at    func(address string) error
	tried []string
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
	d.tried = append(d.tried, p.Address)
	if len(d.errs) > 0 {
		err := d.errs[0]
		d.errs = d.errs[1:]
		d.mu.Unlock()
		return nil, err
	}
	refuse, preview, at := d.refuse, d.preview, d.at
	d.mu.Unlock()
	if p.Address == "" {
		return nil, driver.ErrNoAddress
	}
	if at != nil {
		if err := at(p.Address); err != nil {
			return nil, err
		}
	}
	if p.AccessCode == "" {
		return nil, driver.ErrNoAccessCode
	}
	if p.AccessCode == refuse {
		return nil, driver.ErrAccessRefused
	}
	if p.CAFile != "" {
		if data, err := os.ReadFile(p.CAFile); err != nil || string(data) != goodCA {
			return nil, fmt.Errorf("%w for printer %s: %s is not the CA", driver.ErrCAFile, p.Serial, p.CAFile)
		}
	}
	s := &fakeSession{events: make(chan driver.Event, 16)}
	d.sessions <- s
	if preview != nil {
		return &previewSession{fakeSession: s, preview: preview}, nil
	}
	return s, nil
}

// addresses is every address Connect was given, in order.
func (d *fakeDriver) addresses() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.tried...)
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

// server is a fake Layerdeck server that records each request. An answer
// with a negative status drops the connection, as a network failure.
type server struct {
	*httptest.Server
	mu         sync.Mutex
	requests   []request
	answer     func(r request) (int, string)
	retryAfter string // a 429's Retry-After; "" sends none
}

type request struct {
	Method, Path, Token string
	Body                map[string]any
}

func newServer(t *testing.T) *server {
	s := &server{answer: func(request) (int, string) { return http.StatusOK, `{}` }, retryAfter: "120"}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		req := request{Method: r.Method, Path: r.URL.EscapedPath(), Token: r.Header.Get("Authorization")}
		_ = json.Unmarshal(raw, &req.Body)
		s.mu.Lock()
		s.requests = append(s.requests, req)
		answer, retryAfter := s.answer, s.retryAfter
		s.mu.Unlock()
		status, body := answer(req)
		if status < 0 {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
			return
		}
		if status == http.StatusTooManyRequests && retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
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

func (s *server) setRetryAfter(v string) {
	s.mu.Lock()
	s.retryAfter = v
	s.mu.Unlock()
}

// all is every request seen, in order.
func (s *server) all() []request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]request(nil), s.requests...)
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

	mu       sync.Mutex
	reported []string // every state and detail, as "state: detail"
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
	r.w.filePoll = 10 * time.Millisecond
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
		r.done <- r.w.Run(ctx, func(state, detail string) {
			r.mu.Lock()
			r.reported = append(r.reported, state+": "+detail)
			r.mu.Unlock()
			r.states <- [2]string{state, detail}
		})
	}()
	r.t.Cleanup(func() { _ = r.stop() })
}

// details is every state and detail reported so far.
func (r *rig) details() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.reported, "\n")
}

// breakStore points the outbox at a folder inside a file, so Put fails.
func (r *rig) breakStore() {
	r.t.Helper()
	blocker := filepath.Join(r.t.TempDir(), "file")
	if err := writeFile(blocker); err != nil {
		r.t.Fatal(err)
	}
	r.store.Dir = filepath.Join(blocker, "outbox")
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

// deliver hands the watcher an event and returns once it was handled: a
// copy that changes nothing follows it, and is taken only after it.
func (r *rig) deliver(s *fakeSession, ev driver.Event) {
	r.t.Helper()
	s.events <- ev
	s.events <- driver.Event{At: ev.At, Job: ev.Job, Trays: ev.Trays}
	eventually(r.t, "the event handled", func() bool { return len(s.events) == 0 })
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
	if device, ok := got.Body["device"]; ok {
		t.Fatalf("device = %v; no firmware is known, so the report has none", device)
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

	r.deliver(s, driver.Event{At: r.clock.Now(), TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayEmpty)})
	r.clock.add(10 * time.Second)
	r.deliver(s, driver.Event{At: r.clock.Now(), TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayLoaded)})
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

// A tray event the driver stamped before a tick's sync, but handled after
// it, is still a change: it is synced once it settles, not at the next
// heartbeat.
func TestATrayChangeStampedBeforeASyncIsStillSynced(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayLoaded)}
	eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	r.clock.add(5 * time.Minute)
	eventually(t, "the heartbeat sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })

	r.deliver(s, driver.Event{At: r.clock.Now().Add(-time.Second), TraysChanged: true, Trays: trays(driver.TrayLoaded, driver.TrayEmpty)})
	r.clock.add(debounce)
	eventually(t, "the settled sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 3 })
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
	r.breakStore()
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
		{fmt.Errorf("%w for printer 01P00A000000001: its certificate is not signed by ca.pem", driver.ErrCAFile),
			StateCAFile, `not signed by ca.pem; check that the file holds the CA certificate (PEM) that signed the certificate of printer 01P00A000000001, or name another with "ca_file": "FILE" in the entry of printer 01P00A000000001 in `},
		{fmt.Errorf("%w: the certificate at 192.168.1.110 names \"X\", not serial 01P00A000000001", driver.ErrWrongPrinter),
			StateWrongPrinter, `not serial 01P00A000000001; put the address of printer 01P00A000000001 as "ip": "ADDRESS" in the entry of printer 01P00A000000001 in `},
	} {
		t.Run(c.state, func(t *testing.T) {
			r := newRig(t, printerConfig())
			r.drv.errs = []error{c.err}
			r.run()
			detail := r.state(c.state)
			if !strings.Contains(detail, c.fix) || strings.Contains(detail, "12345678") {
				t.Fatalf("detail = %q, want the fix %q and never the access code", detail, c.fix)
			}
			if c.state == StateWrongPrinter && strings.Contains(detail, "ca_file") {
				t.Fatalf("detail = %q: the CA file is not what is wrong", detail)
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
	t.Run(StateNoAccessCode, func(t *testing.T) {
		p := printerConfig()
		p.AccessCode = ""
		r := newRig(t, p)
		r.run()
		if detail := r.state(StateNoAccessCode); !strings.Contains(detail, `"access_code_file": "FILE"`) {
			t.Fatalf("detail = %q", detail)
		}
		time.Sleep(50 * time.Millisecond)
		if n := r.drv.connected(); n != 1 {
			t.Fatalf("%d connects: the code did not change, so it must wait", n)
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

// A rename on the website, which the account merge writes into the
// config, does not restart the watcher: the name is left out of the
// fingerprint. Any other change still does.
func TestARenameDoesNotChangeTheFingerprint(t *testing.T) {
	p := printerConfig()
	renamed := p
	renamed.Name = "Garage"
	if New(newFakeDriver(), p, Deps{}).Fingerprint() != New(newFakeDriver(), renamed, Deps{}).Fingerprint() {
		t.Error("a new name changes the fingerprint")
	}
	other := p
	other.PrinterID = "another"
	if New(newFakeDriver(), p, Deps{}).Fingerprint() == New(newFakeDriver(), other, Deps{}).Fingerprint() {
		t.Error("a new printer_id leaves the fingerprint as it was")
	}
}

func writeFile(path string) error { return os.WriteFile(path, []byte("x"), 0o600) }

func TestEachRunHasItsOwnInstance(t *testing.T) {
	a, b := NewInstance(), NewInstance()
	if len(a) != 12 || a == b || strings.Trim(a, "0123456789abcdef") != "" {
		t.Fatalf("instances %q and %q", a, b)
	}
}

// writeCode replaces an access code file at once, as an editor saves it.
func writeCode(t *testing.T, path, code string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(code+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestAFixedAccessCodeFileWakesAStuckWatcher(t *testing.T) {
	codeFile := func(t *testing.T) (config.Printer, string) {
		p := printerConfig()
		p.AccessCode = ""
		p.AccessCodeFile = filepath.Join(t.TempDir(), "access-code")
		return p, p.AccessCodeFile
	}
	t.Run(StateAccessRefused, func(t *testing.T) {
		p, file := codeFile(t)
		writeCode(t, file, "11111111")
		r := newRig(t, p)
		r.drv.refuse = "11111111"
		r.run()
		if detail := r.state(StateAccessRefused); !strings.Contains(detail, "write it to "+file) ||
			strings.Contains(detail, `"access_code_file": "FILE"`) {
			t.Fatalf("detail = %q", detail)
		}
		time.Sleep(50 * time.Millisecond)
		if n := r.drv.connected(); n != 1 {
			t.Fatalf("%d connects before the code changed", n)
		}
		writeCode(t, file, "22222222")
		r.state(StateConnected)
		r.session()
		if n := r.drv.connected(); n != 2 {
			t.Fatalf("%d connects", n)
		}
		if d := r.details(); strings.Contains(d, "11111111") || strings.Contains(d, "22222222") {
			t.Fatalf("a detail shows the access code:\n%s", d)
		}
		if err := r.stop(); err != nil {
			t.Fatalf("Run = %v", err)
		}
	})
	t.Run(StateNoAccessCode, func(t *testing.T) {
		p, file := codeFile(t)
		r := newRig(t, p)
		r.run()
		// The entry names a file already: the fix is that file, not a new line.
		if detail := r.state(StateNoAccessCode); !strings.Contains(detail, "write the code from the printer's screen to "+file) ||
			!strings.Contains(detail, "create the file") || !strings.Contains(detail, "printer 01P00A000000001") ||
			strings.Contains(detail, `"access_code_file": "FILE"`) {
			t.Fatalf("detail = %q", detail)
		}
		time.Sleep(50 * time.Millisecond)
		if n := r.drv.connected(); n != 0 {
			t.Fatalf("%d connects with no code", n)
		}
		writeCode(t, file, "22222222")
		r.state(StateConnected)
		r.session()
		if d := r.details(); strings.Contains(d, "22222222") {
			t.Fatalf("a detail shows the access code:\n%s", d)
		}
		if err := r.stop(); err != nil {
			t.Fatalf("Run = %v", err)
		}
	})
}

// An empty access_code_file is named too: it is the file to fix.
func TestAnEmptyAccessCodeFileIsNamed(t *testing.T) {
	p := printerConfig()
	p.AccessCode = ""
	p.AccessCodeFile = filepath.Join(t.TempDir(), "access-code")
	writeCode(t, p.AccessCodeFile, "")
	r := newRig(t, p)
	r.run()
	if detail := r.state(StateNoAccessCode); !strings.Contains(detail, "write the code from the printer's screen to "+p.AccessCodeFile) ||
		!strings.Contains(detail, "printer 01P00A000000001") {
		t.Fatalf("detail = %q", detail)
	}
}

// The log says what a stuck watcher waits for once: every detail names the
// printer already.
func TestAStuckWatcherLogsItsDetailOnce(t *testing.T) {
	var logs bytes.Buffer
	t.Cleanup(logx.SetOutput(&logs))
	r := newRig(t, printerConfig())
	r.drv.errs = []error{driver.ErrAccessRefused}
	r.run()
	detail := r.state(StateAccessRefused)
	if err := r.stop(); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if !strings.Contains(logs.String(), " WARNING "+detail+"\n") {
		t.Fatalf("log:\n%s\nwant the line %q", logs.String(), detail)
	}
	if strings.Contains(logs.String(), "12345678") {
		t.Fatal("the log shows the access code")
	}
}

// goodCA is what fakeDriver takes as the printer's CA file.
const goodCA = "the printer's CA"

// A CA file fixed in place, or one that was missing for a while (a mount
// not ready yet), wakes a stuck watcher: the settings, and so the
// fingerprint, did not change.
func TestAFixedCAFileWakesAStuckWatcher(t *testing.T) {
	for _, c := range []struct{ name, first string }{{"wrong", "not the CA"}, {"missing", ""}} {
		t.Run(c.name, func(t *testing.T) {
			p := printerConfig()
			p.CertSHA256, p.CAFile = "", filepath.Join(t.TempDir(), "ca.pem")
			if c.first != "" {
				writeCode(t, p.CAFile, c.first)
			}
			r := newRig(t, p)
			r.run()
			r.state(StateCAFile)
			time.Sleep(50 * time.Millisecond)
			if n := r.drv.connected(); n != 1 {
				t.Fatalf("%d connects before the CA file changed", n)
			}
			if err := os.WriteFile(p.CAFile, []byte(goodCA), 0o600); err != nil {
				t.Fatal(err)
			}
			r.state(StateConnected)
			r.session()
			if err := r.stop(); err != nil {
				t.Fatalf("Run = %v", err)
			}
		})
	}
}

// failure is an answer that holds the next send, and for how long.
type failure struct {
	name       string
	status     int
	retryAfter string
	hold       time.Duration
}

// failures hold a tray report and a print event alike.
var failures = []failure{
	{"429 with Retry-After", http.StatusTooManyRequests, "120", 120 * time.Second},
	{"429 without Retry-After", http.StatusTooManyRequests, "", time.Minute},
	{"500", http.StatusInternalServerError, "", 30 * time.Second},
	{"network failure", -1, "", 30 * time.Second},
}

func TestAFailedSyncHoldsTheNext(t *testing.T) {
	cases := append(slices.Clone(failures),
		failure{"401", http.StatusUnauthorized, "", 5 * time.Minute},
		failure{"422 counts as a sync", http.StatusUnprocessableEntity, "", 5 * time.Minute},
	)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, printerConfig())
			r.srv.setRetryAfter(c.retryAfter)
			r.srv.setAnswer(func(q request) (int, string) {
				if strings.HasSuffix(q.Path, "/ams") {
					return c.status, `{}`
				}
				return http.StatusOK, `{}`
			})
			r.run()
			s := r.session()
			s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
			eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
			r.clock.add(c.hold - time.Second)
			time.Sleep(50 * time.Millisecond)
			if n := len(r.srv.seen("POST", "/ams")); n != 1 {
				t.Fatalf("%d syncs within %s", n, c.hold)
			}
			r.clock.add(time.Second)
			eventually(t, "the sync after the hold", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })
		})
	}
}

func TestARefusedSyncWaitsForTheNextChangeToSettle(t *testing.T) {
	r := newRig(t, printerConfig())
	r.srv.setAnswer(func(q request) (int, string) {
		if strings.HasSuffix(q.Path, "/ams") {
			return http.StatusUnprocessableEntity, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	r.clock.add(time.Second)
	r.deliver(s, driver.Event{At: r.clock.Now(), TraysChanged: true, Trays: trays(driver.TrayEmpty)})
	r.clock.add(19 * time.Second)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("POST", "/ams")); n != 1 {
		t.Fatalf("%d syncs before the change settled; a refused sync counts as one", n)
	}
	r.clock.add(time.Second)
	eventually(t, "the settled sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 2 })
}

// runningJob is a snapshot with job key printing.
func runningJob(r *rig, key string) driver.Event {
	return driver.Event{At: r.clock.Now(), Snapshot: true, Trays: trays(driver.TrayLoaded), Job: driver.Job{
		Phase: driver.PhaseRunning, Key: key, StartedAt: r.clock.Now(), Percent: intp(10),
	}}
}

func TestAnEventSentFromMemoryIsRetriedAfterAPassingFailure(t *testing.T) {
	cases := append(slices.Clone(failures), failure{"401", http.StatusUnauthorized, "", 30 * time.Second})
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, printerConfig())
			r.breakStore()
			r.srv.setRetryAfter(c.retryAfter)
			r.srv.setAnswer(func(q request) (int, string) {
				if strings.HasSuffix(q.Path, "/print-events") {
					return c.status, `{}`
				}
				return http.StatusOK, `{}`
			})
			r.run()
			r.session().events <- runningJob(r, "7")
			eventually(t, "the first send", func() bool { return len(r.srv.seen("POST", "/print-events")) == 1 })
			r.clock.add(c.hold - time.Second)
			time.Sleep(50 * time.Millisecond)
			if n := len(r.srv.seen("POST", "/print-events")); n != 1 {
				t.Fatalf("%d sends within %s", n, c.hold)
			}
			r.srv.setAnswer(func(request) (int, string) { return http.StatusOK, `{}` })
			r.clock.add(time.Second)
			eventually(t, "the retry", func() bool { return len(r.srv.seen("POST", "/print-events")) == 2 })
			r.clock.add(time.Hour)
			time.Sleep(50 * time.Millisecond)
			if n := len(r.srv.seen("POST", "/print-events")); n != 2 {
				t.Fatalf("%d sends of a delivered event", n)
			}
		})
	}
}

func TestARefusedEventIsDroppedAndTheNextIsSent(t *testing.T) {
	r := newRig(t, printerConfig())
	r.breakStore()
	r.srv.setAnswer(func(q request) (int, string) {
		if strings.HasSuffix(q.Path, "/print-events") {
			return http.StatusInternalServerError, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	s := r.session()
	start := runningJob(r, "7")
	s.events <- start
	eventually(t, "the start event", func() bool { return len(r.srv.seen("POST", "/print-events")) == 1 })
	end := start
	end.Snapshot = false
	end.Job.Phase = driver.PhaseFinished
	s.events <- end
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("POST", "/print-events")); n != 1 {
		t.Fatalf("%d sends: the end event waits behind the start event", n)
	}
	r.srv.setAnswer(func(q request) (int, string) {
		if strings.HasSuffix(q.Path, "/print-events") && q.Body["state"] == "started" {
			return http.StatusUnprocessableEntity, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.clock.add(30 * time.Second)
	eventually(t, "the end event", func() bool { return len(r.srv.seen("POST", "/print-events")) == 3 })
	sent := r.srv.seen("POST", "/print-events")
	if sent[1].Body["state"] != "started" || sent[2].Body["state"] != "completed" {
		t.Fatalf("sent %v then %v", sent[1].Body["state"], sent[2].Body["state"])
	}
	r.clock.add(time.Hour)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("POST", "/print-events")); n != 3 {
		t.Fatalf("%d sends: the refused event was sent again", n)
	}
}

func TestProgressWaitsUntilTheStartEventIsDelivered(t *testing.T) {
	r := newRig(t, printerConfig())
	r.breakStore()
	r.srv.setAnswer(func(q request) (int, string) {
		if strings.HasSuffix(q.Path, "/print-events") {
			return http.StatusInternalServerError, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	r.session().events <- runningJob(r, "g")
	eventually(t, "the start event", func() bool { return len(r.srv.seen("POST", "/print-events")) == 1 })
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("PUT", "/progress")); n != 0 {
		t.Fatalf("%d progress reports before the start event was delivered", n)
	}
	r.srv.setAnswer(func(request) (int, string) { return http.StatusOK, `{}` })
	r.clock.add(30 * time.Second)
	eventually(t, "the progress", func() bool { return len(r.srv.seen("PUT", "/jobs/g/progress")) == 1 })
	events := 0
	for _, q := range r.srv.all() {
		switch {
		case strings.HasSuffix(q.Path, "/print-events"):
			events++
		case strings.HasSuffix(q.Path, "/progress") && events < 2:
			t.Fatal("progress was sent before the start event was delivered")
		}
	}
}

// A panic in the progress sender, a goroutine of the watcher's own, fails
// the watcher (Run returns its error, and the daemon starts it again)
// instead of ending the daemon. The panic's value is not kept: it could
// hold part of a request.
func TestAPanicInTheProgressSenderFailsTheWatcher(t *testing.T) {
	r := newRig(t, printerConfig())
	var boom atomic.Bool
	url := r.srv.URL
	r.w.deps.Settings = func() (string, string) {
		if boom.Load() {
			panic("tok-SECRET")
		}
		return url, "tok"
	}
	r.run()
	s := r.session()
	s.events <- runningJob(r, "job/1")
	progress := "/v1/printers/" + printerID + "/jobs/job%2F1/progress"
	eventually(t, "the first progress", func() bool { return len(r.srv.seen("PUT", progress)) == 1 })

	// From here only the sender reads the settings: nothing is pending and
	// no sync is due.
	boom.Store(true)
	r.clock.add(20 * time.Second)
	next := runningJob(r, "job/1")
	next.Snapshot, next.Job.Percent = false, intp(50)
	s.events <- next
	select {
	case err := <-r.done:
		r.cancel = nil
		want := "the progress sender of printer 01P00A000000001 panicked (string)"
		if err == nil || err.Error() != want {
			t.Fatalf("Run = %v, want %q", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not fail after its progress sender panicked")
	}
}

// lockedLog is a log the test reads while the watcher writes it.
type lockedLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// settingsSwitch gives the rig's server and token, or none while broken,
// as the daemon's Settings does while the config cannot be read.
func settingsSwitch(r *rig, broken *atomic.Bool) func() (string, string) {
	url := r.srv.URL
	return func() (string, string) {
		if broken.Load() {
			return "", ""
		}
		return url, "tok"
	}
}

// While the config cannot be read, a job event is still saved in the
// outbox, for the server the settings gave last, so a daemon stopped
// meanwhile does not lose it; nothing is sent without a token, and
// nothing is logged each second.
func TestAnEventIsSavedForTheLastServerWhileTheConfigCannotBeRead(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r := newRig(t, printerConfig())
	var broken atomic.Bool
	r.w.deps.Settings = settingsSwitch(r, &broken)
	r.run()
	s := r.session()
	r.deliver(s, driver.Event{At: r.clock.Now(), Snapshot: true, Trays: trays(driver.TrayLoaded)})

	broken.Store(true)
	s.events <- runningJob(r, "job/1")
	eventually(t, "the start event saved", func() bool { return r.store.Count() == 1 })
	time.Sleep(100 * time.Millisecond) // ten ticks
	if out := logs.String(); strings.Contains(out, "not saving") {
		t.Errorf("the log says the event is not saved:\n%s", out)
	}
	if n := len(r.srv.seen("POST", "/print-events")); n != 0 {
		t.Errorf("%d print events sent with no token", n)
	}
}

// With no server ever given, the event waits in memory, quietly, and is
// saved once the settings give one.
func TestAnEventWaitsQuietlyForAServer(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r := newRig(t, printerConfig())
	var broken atomic.Bool
	broken.Store(true)
	r.w.deps.Settings = settingsSwitch(r, &broken)
	r.run()
	s := r.session()
	s.events <- runningJob(r, "job/1")
	time.Sleep(100 * time.Millisecond) // ten ticks
	if n := r.store.Count(); n != 0 {
		t.Fatalf("%d items saved with no server", n)
	}
	if out := logs.String(); strings.Contains(out, "not saving") {
		t.Errorf("the log says the event is not saved, each tick:\n%s", out)
	}
	broken.Store(false)
	eventually(t, "the start event saved", func() bool { return r.store.Count() == 1 })
}

// A panic while the pacer is asked (here the clock's) leaves its lock
// free, so the progress sender never waits on it for good while the
// watcher shows connected.
func TestAPanicWhileAskingThePacerLeavesItsLockFree(t *testing.T) {
	r := newRig(t, printerConfig())
	r.w.lastJob = driver.Job{Phase: driver.PhaseRunning, Key: "job/1", Percent: intp(10)}
	r.w.deps.Now = func() time.Time { panic("the clock") }
	func() {
		defer func() { _ = recover() }()
		r.w.offerProgress(make(chan progressItem, 1))
	}()
	if !r.w.mu.TryLock() {
		t.Fatal("the pacer's lock is still held after the panic")
	}
	r.w.mu.Unlock()
}

// A job's end goes to the local history, once, with its result; its start
// does not.
func TestAJobsEndIsRecordedInTheHistory(t *testing.T) {
	r := newRig(t, config.Printer{Serial: "01P00A000000001", PrinterID: printerID, Name: "Bench", IP: "192.168.1.110",
		AccessCode: "12345678", CertSHA256: strings.Repeat("ab", 32)})
	var mu sync.Mutex
	var got []history.Entry
	r.w.deps.Record = func(e history.Entry) {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
	}
	recorded := func() []history.Entry {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
	r.run()
	s := r.session()
	start := runningJob(r, "7")
	start.Job.Name = "benchy"
	r.deliver(s, start)
	if n := len(recorded()); n != 0 {
		t.Fatalf("a start was recorded: %+v", recorded())
	}
	end := start
	end.Snapshot = false
	end.Job.Phase = driver.PhaseFinished
	r.deliver(s, end)
	r.deliver(s, end)
	eventually(t, "the end recorded", func() bool { return len(recorded()) > 0 })
	h := recorded()
	if len(h) != 1 || h[0].Title != "benchy" || h[0].Printer != "Bench" || h[0].Result != "completed" ||
		h[0].From != history.FromPrinter || h[0].At == "" || h[0].Server == "" {
		t.Errorf("recorded %+v", h)
	}
}

// The live job and the slots are the last event's, while a session is
// open; no job once it ends, nothing once the session closes.
func TestLiveIsTheLastEventsJobAndSlots(t *testing.T) {
	r := newRig(t, printerConfig())
	if job, slots := r.w.Live(); job != nil || slots != nil {
		t.Fatalf("before a session: %+v %+v", job, slots)
	}
	r.run()
	s := r.session()
	ev := runningJob(r, "7")
	ev.Job.Name, ev.Job.Layer, ev.Job.TotalLayers, ev.Job.RemainingMin = "benchy", intp(12), intp(80), intp(34)
	ev.Trays.Trays[0].Filament = &driver.Filament{Material: "PETG", Name: "Bambu PETG HF", ColourHex: "FF8800FF"}
	ev.Trays.Trays[0].RemainPct = intp(70)
	r.deliver(s, ev)
	job, slots := r.w.Live()
	if job == nil || job.Name != "benchy" || job.Phase != "running" || *job.Percent != 10 || *job.Layer != 12 ||
		*job.TotalLayers != 80 || *job.RemainingMin != 34 {
		t.Errorf("job %+v", job)
	}
	if len(slots) != 1 || slots[0].Material != "PETG" || slots[0].Name != "Bambu PETG HF" || slots[0].Colour != "FF8800" ||
		*slots[0].Remaining != 70 || slots[0].State != "loaded" {
		t.Errorf("slots %+v", slots)
	}
	idle := ev
	idle.Job = driver.Job{Phase: driver.PhaseIdle}
	r.deliver(s, idle)
	if job, slots := r.w.Live(); job != nil || len(slots) != 1 {
		t.Errorf("idle: %+v %+v", job, slots)
	}
	s.end(nil)
	eventually(t, "the live state cleared", func() bool {
		job, slots := r.w.Live()
		return job == nil && slots == nil
	})
}

// Text from the printer reaches the live state and the history with the
// control characters a terminal acts on dropped, and a colour only when it
// is hex.
func TestPrinterTextIsMadeSafe(t *testing.T) {
	r := newRig(t, printerConfig())
	var mu sync.Mutex
	var got []history.Entry
	r.w.deps.Record = func(e history.Entry) {
		mu.Lock()
		got = append(got, e)
		mu.Unlock()
	}
	recorded := func() []history.Entry {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
	r.run()
	s := r.session()
	ev := runningJob(r, "7")
	ev.Job.Name = "bench\x1b[2J\x1b]52;c;cm0gLXJm\x07y"
	ev.Trays.Trays[0].Filament = &driver.Filament{Material: "PLA\x1b[31m", Name: "Basic\x1b]8;;http://x\x1b\\", ColourHex: "\x1b[1mFF"}
	r.deliver(s, ev)
	job, slots := r.w.Live()
	if job == nil || strings.ContainsAny(job.Name, "\x1b\x07") || job.Name != "bench[2J]52;c;cm0gLXJmy" {
		t.Errorf("job %+v", job)
	}
	if len(slots) != 1 || slots[0].Material != "PLA[31m" || slots[0].Name != "Basic]8;;http://x\\" || slots[0].Colour != "" {
		t.Errorf("slots %+v", slots)
	}
	ev.Trays.Trays[0].ColourHex = "GG8800FF"
	r.deliver(s, ev)
	if _, slots := r.w.Live(); len(slots) != 1 || slots[0].Colour != "" {
		t.Errorf("a colour that is not hex: %+v", slots)
	}
	end := ev
	end.Snapshot = false
	end.Job.Phase = driver.PhaseFinished
	r.deliver(s, end)
	eventually(t, "the end recorded", func() bool { return len(recorded()) > 0 })
	if h := recorded(); h[0].Title != "bench[2J]52;c;cm0gLXJmy" {
		t.Errorf("recorded %+v", h)
	}
}
