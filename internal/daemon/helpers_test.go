package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/testenv"
)

// fakeAPI is the Layerdeck server as far as the daemon uses it: the event
// stream (a hello, then nothing until the stream is cut) and POST
// /v1/prints. A request with a token it does not accept gets 401; while it
// is down, every request gets 503.
type fakeAPI struct {
	srv     *httptest.Server
	mu      sync.Mutex
	tokens  map[string]bool
	down    bool
	cut     chan struct{}
	streams int
	prints  []string // "<token> <key>" of each accepted print
	tries   int      // every request to /v1/prints
	// beforePrint, when set, runs on each request to /v1/prints, with its
	// token, before the answer.
	beforePrint func(token string)
	// printers is the answer to GET /v1/bridge/printers; reads counts
	// those requests, answered or not.
	printers []map[string]string
	reads    int
	// reports is each body posted to /v1/bridge/health and
	// /v1/bridge/crashes, by path; those answer 204 when takeReports is
	// set, else 404 (a server too old).
	reports     map[string][][]byte
	takeReports bool
}

func newAPI(t *testing.T, tokens ...string) *fakeAPI {
	t.Helper()
	a := &fakeAPI{cut: make(chan struct{})}
	a.accept(tokens...)
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	return a
}

func (a *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	a.mu.Lock()
	down, ok, cut, before := a.down, a.tokens[token], a.cut, a.beforePrint
	switch r.URL.Path {
	case "/v1/prints":
		a.tries++
	case "/v1/bridge/printers":
		a.reads++
	}
	printers := a.printers
	a.mu.Unlock()
	if before != nil && r.URL.Path == "/v1/prints" {
		before(token)
	}
	switch {
	case down:
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	case !ok:
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED"}}`)
		return
	}
	switch r.URL.Path {
	case "/v1/bridge/events":
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
		w.(http.Flusher).Flush()
		a.mu.Lock()
		a.streams++
		a.mu.Unlock()
		select {
		case <-r.Context().Done():
		case <-cut:
		}
	case "/v1/prints":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.mu.Lock()
		a.prints = append(a.prints, fmt.Sprintf("%s %v", token, body["key"]))
		a.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "{}")
	case "/v1/bridge/health", "/v1/bridge/crashes":
		raw, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		take := a.takeReports
		if a.reports == nil {
			a.reports = map[string][][]byte{}
		}
		a.reports[r.URL.Path] = append(a.reports[r.URL.Path], raw)
		a.mu.Unlock()
		if !take {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "/v1/bridge/printers":
		if printers == nil {
			printers = []map[string]string{}
		}
		_ = json.NewEncoder(w).Encode(printers)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *fakeAPI) url() string { return a.srv.URL }

// posted is the bodies posted to path so far.
func (a *fakeAPI) posted(path string) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([][]byte(nil), a.reports[path]...)
}

// accept makes tokens the only ones accepted from now on.
func (a *fakeAPI) accept(tokens ...string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokens = map[string]bool{}
	for _, tok := range tokens {
		a.tokens[tok] = true
	}
}

func (a *fakeAPI) setBeforePrint(f func(token string)) {
	a.mu.Lock()
	a.beforePrint = f
	a.mu.Unlock()
}

// setPrinters is the account's printer list from now on.
func (a *fakeAPI) setPrinters(printers ...map[string]string) {
	a.mu.Lock()
	a.printers = printers
	a.mu.Unlock()
}

func (a *fakeAPI) printerReads() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reads
}

func (a *fakeAPI) setDown(down bool) {
	a.mu.Lock()
	a.down = down
	a.mu.Unlock()
}

// cutStreams ends every open event stream, as a dropped network does.
func (a *fakeAPI) cutStreams() {
	a.mu.Lock()
	close(a.cut)
	a.cut = make(chan struct{})
	a.mu.Unlock()
}

func (a *fakeAPI) sent() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.prints...)
}

func (a *fakeAPI) streamCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.streams
}

func (a *fakeAPI) printTries() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tries
}

// running is a daemon a test started.
type running struct {
	d      *Daemon
	socket string
	store  *outbox.Store
	stop   func()
}

var sockets atomic.Int32

// socketPath is a control socket of the test's own: a short path under
// testenv's root (a Unix socket path must stay under 104 bytes on macOS),
// or a pipe under the test run's pipe on Windows.
func socketPath() string {
	n := sockets.Add(1)
	if runtime.GOOS == "windows" {
		return fmt.Sprintf("%s-d%d", control.Path(), n)
	}
	return filepath.Join(testenv.Root(), fmt.Sprintf("d%d.sock", n))
}

// quickWait is the listener's sleep between connections, shortened.
func quickWait(ctx context.Context, _ time.Duration) bool {
	t := time.NewTimer(20 * time.Millisecond)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// start runs a daemon on the outbox folder dir until the test ends (or
// until stop), with timings in milliseconds. change, when set, adjusts the
// options first.
func start(t *testing.T, dir string, change func(*Options)) *running {
	t.Helper()
	client := api.NewClient("layerdeck/test", netx.Dial())
	store := outbox.New(dir, client)
	o := Options{
		Client: client, Store: store, Script: "layerdeck", Version: "2.0.0-test", Stderr: io.Discard,
		Socket: socketPath(), ConfigPoll: 20 * time.Millisecond,
		RestartFirst: 10 * time.Millisecond, RestartMax: 50 * time.Millisecond,
		Loop: outbox.LoopOptions{Poll: 20 * time.Millisecond, Every: time.Hour, RetryFirst: 50 * time.Millisecond,
			MaxBackoff: 100 * time.Millisecond, LockedRetry: 50 * time.Millisecond, FlushWait: 50 * time.Millisecond},
		Silence: 30 * time.Second,
		Wait:    quickWait,
		Launch: func() launch.Info {
			return launch.Info{Command: "layerdeck run", Runner: "service", PID: 4242, StartedAt: "2026-12-03T08:00:00Z"}
		},
	}
	if change != nil {
		change(&o)
	}
	ready := make(chan struct{})
	o.OnReady = func() { close(ready) }
	d := New(o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("the daemon did not start: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("the daemon was not ready within 5 s")
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Run: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return &running{d: d, socket: o.Socket, store: store, stop: stop}
}

// ownConfig gives the test a config file of its own.
func ownConfig(t *testing.T) {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
}

func save(t *testing.T, cfg config.Config) {
	t.Helper()
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
}

// putPrint saves a print as the hook does.
func putPrint(t *testing.T, s *outbox.Store, server, key string) {
	t.Helper()
	if _, err := s.Put("print", key, http.MethodPost, "/v1/prints", map[string]any{"key": key}, server, key, ""); err != nil {
		t.Fatal(err)
	}
}

func poke(t *testing.T, r *running) {
	t.Helper()
	if err := control.Poke(context.Background(), netx.Dial(), r.socket, time.Second); err != nil {
		t.Fatal(err)
	}
}

func reload(t *testing.T, r *running) {
	t.Helper()
	if err := control.Reload(context.Background(), netx.Dial(), r.socket, time.Second); err != nil {
		t.Fatal(err)
	}
}

func statusOf(t *testing.T, r *running) control.Status {
	t.Helper()
	st, err := control.GetStatus(context.Background(), netx.Dial(), r.socket, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func hasProblem(st control.Status, id string) bool {
	for _, p := range st.Problems {
		if p.ID == id {
			return true
		}
	}
	return false
}
