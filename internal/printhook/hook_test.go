package printhook

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/state"
)

type hookReply struct {
	status int
	body   string
}

type hookRequest struct {
	path   string
	header http.Header
	raw    []byte
}

// hookServer answers in order and records each request; 201 {"id":"p1"}
// once the script runs out. hold, when it returns true for a body, keeps
// that request open until the client gives up.
type hookServer struct {
	mu       sync.Mutex
	replies  []hookReply
	requests []hookRequest
	hold     func(raw []byte) bool
	started  chan struct{}
	url      string
}

func newHookServer(t *testing.T, replies ...hookReply) *hookServer {
	t.Helper()
	s := &hookServer{replies: replies, started: make(chan struct{}, 100)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.requests = append(s.requests, hookRequest{r.URL.Path, r.Header.Clone(), raw})
		next := hookReply{201, `{"id":"p1"}`}
		if len(s.replies) > 0 {
			next, s.replies = s.replies[0], s.replies[1:]
		}
		hold := s.hold
		s.mu.Unlock()
		select {
		case s.started <- struct{}{}:
		default:
		}
		if hold != nil && hold(raw) {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func holdAll([]byte) bool { return true }

func (s *hookServer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.requests {
		out = append(out, r.path)
	}
	return out
}

func (s *hookServer) request(i int) hookRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[i]
}

func (s *hookServer) all() []hookRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]hookRequest(nil), s.requests...)
}

func (s *hookServer) bodies(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, r := range s.all() {
		var m map[string]any
		_ = json.Unmarshal(r.raw, &m)
		out = append(out, m)
	}
	return out
}

// freeServerURL is a loopback address nothing listens on.
func freeServerURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return "http://" + addr
}

type hookEnv struct {
	logPath string
	opened  *[]string
	store   *outbox.Store
}

// newHookEnv gives the test its own config, log, state folder and runtime
// folder (short, for a Unix socket path).
func newHookEnv(t *testing.T, cfg *config.Config) hookEnv {
	t.Helper()
	dir := t.TempDir()
	run, err := os.MkdirTemp("", "ldh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	t.Setenv("XDG_RUNTIME_DIR", run)
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
	t.Setenv("LOCALAPPDATA", filepath.Join(dir, "local"))
	t.Setenv("HOME", filepath.Join(dir, "home"))
	t.Setenv("USERPROFILE", filepath.Join(dir, "home"))
	t.Setenv("LAYERDECK_LOG", filepath.Join(dir, "log.txt"))
	t.Setenv("LAYERDECK_LINK_WAIT", "0")
	t.Setenv("SLIC3R_PP_OUTPUT_NAME", "")
	t.Cleanup(config.SetPath(filepath.Join(dir, config.FileName)))
	if cfg != nil {
		if err := config.Save(*cfg); err != nil {
			t.Fatal(err)
		}
	}
	old := openBrowser
	t.Cleanup(func() { openBrowser = old })
	e := hookEnv{
		logPath: filepath.Join(dir, "log.txt"),
		opened:  &[]string{},
		store:   outbox.New(state.OutboxDir(), api.NewClient("layerdeck/test", netx.Dial())),
	}
	openBrowser = func(u string) bool { *e.opened = append(*e.opened, u); return true }
	return e
}

func (e hookEnv) logText() string {
	raw, _ := os.ReadFile(e.logPath)
	return string(raw)
}

func (e hookEnv) items(t *testing.T) []*outbox.Item {
	t.Helper()
	var out []*outbox.Item
	for _, f := range e.store.Files() {
		item, err := outbox.ReadItem(f)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, item)
	}
	return out
}

func runHook(args ...string) (int, string, string) {
	var out, errOut bytes.Buffer
	code := Main(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func loadConfig(t *testing.T) config.Config {
	t.Helper()
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func setBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := hookBudget
	hookBudget = d
	t.Cleanup(func() { hookBudget = old })
}

var recordedSlice = fixturePath("bambu_studio_tail.gcode")

func TestASliceIsSavedPostedWithTheTokenAndRemoved(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	r := srv.request(0)
	body := srv.bodies(t)[0]
	if r.path != "/v1/prints" || r.header.Get("Authorization") != "Bearer mat_abc" {
		t.Errorf("request %s %v", r.path, r.header)
	}
	if body["source"] != "script" || len(body["gcode_hash"].(string)) != 64 || body["printer_model"] != "Bambu Lab P2S" {
		t.Errorf("body %v", body)
	}
	if !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$`).MatchString(body["sliced_at"].(string)) {
		t.Errorf("sliced_at %v", body["sliced_at"])
	}
	if len(e.items(t)) != 0 || !strings.Contains(e.logText(), "recorded print p1") {
		t.Errorf("left %d items, log %q", len(e.items(t)), e.logText())
	}
	// The local history has the print, with its outbox item to tell
	// whether it still waits.
	entries, err := history.Read()
	if err != nil || len(entries) != 1 {
		t.Fatalf("history: %+v, %v", entries, err)
	}
	h := entries[0]
	if h.From != history.FromSlicer || h.Printer != "Bambu Lab P2S" || h.Title == "" || h.Grams == nil || *h.Grams <= 0 ||
		!strings.HasSuffix(h.Outbox, ".json") || h.Result != "" || h.Server != srv.url {
		t.Errorf("history entry %+v", h)
	}
}

func TestAReplayedPrintIsSuccess(t *testing.T) {
	srv := newHookServer(t, hookReply{200, `{"id":"p1"}`})
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	if code, _, _ := runHook(recordedSlice); code != 0 || !strings.Contains(e.logText(), "already recorded") {
		t.Errorf("exit %d, log %q", code, e.logText())
	}
}

func TestASliceMadeOfflineIsSentByTheNextRunOnce(t *testing.T) {
	e := newHookEnv(t, &config.Config{Server: freeServerURL(t), Token: "tok"})
	before, _ := os.ReadFile(recordedSlice)
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if after, _ := os.ReadFile(recordedSlice); !bytes.Equal(before, after) {
		t.Fatal("the G-code must never be touched")
	}
	items := e.items(t)
	if len(items) != 1 || items[0].Kind != "print" || items[0].Path != "/v1/prints" || items[0].Attempts != 1 ||
		!strings.Contains(items[0].LastError, "could not reach the server") {
		t.Fatalf("items %+v", items)
	}
	if raw, _ := os.ReadFile(e.store.Files()[0]); bytes.Contains(raw, []byte(`"tok"`)) {
		t.Error("the token is saved with an item")
	}
	if !strings.Contains(e.logText(), "saved print") || !strings.Contains(e.logText(), "to send later") {
		t.Errorf("log %q", e.logText())
	}

	// The same plate for the same server: the reslice replaces the saved
	// item in place, and the next run that reaches the server sends it once.
	offline := items[0].Server
	if code, _, _ := runHook(recordedSlice); code != 0 || len(e.items(t)) != 1 {
		t.Fatalf("exit %d, %d items", code, len(e.items(t)))
	}
	// Another server, set in the config (not with --server, which would
	// drop the token and clear the outbox, as a new server must): the same
	// plate is a print of its own there. It goes once, and never replaces
	// or takes the first server's waiting print.
	srv := newHookServer(t)
	cfg := loadConfig(t)
	cfg.Server = srv.url
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if paths := srv.paths(); len(paths) != 1 || srv.request(0).header.Get("Authorization") != "Bearer tok" {
		t.Errorf("requests %v", paths)
	}
	if left := e.items(t); len(left) != 1 || left[0].Server != offline {
		t.Errorf("left %+v, want only the print for %s", left, offline)
	}
}

func TestAnOlderSliceIsSentBeforeThisOne(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	if _, err := e.store.Put("print", "old", "POST", "/v1/prints", map[string]any{"key": "old"}, srv.url, "old", ""); err != nil {
		t.Fatal(err)
	}
	runHook(recordedSlice)
	bodies := srv.bodies(t)
	if len(bodies) != 2 || bodies[0]["key"] != "old" || bodies[1]["source"] != "script" {
		t.Errorf("sent %v", bodies)
	}
	if !strings.Contains(e.logText(), "sent 1 saved item") {
		t.Errorf("log %q", e.logText())
	}
}

func TestASliceBeforeTheLinkIsApprovedIsKept(t *testing.T) {
	srv := newHookServer(t, hookReply{202, `{}`})
	e := newHookEnv(t, &config.Config{Server: srv.url, PendingLink: &config.PendingLink{Code: "ABC", ClaimSecret: "s"}})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/claim"}) || len(e.items(t)) != 1 || !strings.Contains(e.logText(), "not linked yet") {
		t.Fatalf("requests %v, items %d, log %q", srv.paths(), len(e.items(t)), e.logText())
	}
	srv.mu.Lock()
	srv.replies = []hookReply{{200, `{"token":"new"}`}}
	srv.mu.Unlock()
	runHook(recordedSlice)
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/claim", "/v1/link/claim", "/v1/prints"}) {
		t.Fatalf("requests %v", srv.paths())
	}
	if auth := srv.request(2).header.Get("Authorization"); auth != "Bearer new" || len(e.items(t)) != 0 {
		t.Errorf("auth %q, items %d", auth, len(e.items(t)))
	}
}

func TestARevokedTokenKeepsThePrintAndNamesTheRealBinary(t *testing.T) {
	srv := newHookServer(t, hookReply{401, `{"error":{"code":"UNAUTHORIZED"}}`})
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "revoked"})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if items := e.items(t); len(items) != 1 || !strings.Contains(items[0].LastError, "401") {
		t.Errorf("items %+v", items)
	}
	// The hint names the file that runs: here the test binary.
	if !strings.Contains(e.logText(), "relink with: "+hint.Command("link")) {
		t.Errorf("log %q", e.logText())
	}
}

func TestARefusedPrintGoesToRejected(t *testing.T) {
	srv := newHookServer(t, hookReply{422, `{"error":{"message":"bad consumptions"}}`})
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	runHook(recordedSlice)
	if len(e.items(t)) != 0 || len(e.store.RejectedFiles()) != 1 || !strings.Contains(e.logText(), "refused") {
		t.Errorf("items %d, rejected %v, log %q", len(e.items(t)), e.store.RejectedFiles(), e.logText())
	}
}

// Older items get the budget less the share kept for this print (3 s,
// outbox.mustShare): with a 3.5 s budget an older item that never gets an
// answer is cut after about 0.5 s, the other older items wait, and this
// print is still sent. Counted in requests, not in time.
func TestTheHookSpendsABoundedTimeOnOlderItems(t *testing.T) {
	srv := newHookServer(t)
	srv.hold = func(raw []byte) bool { return !bytes.Contains(raw, []byte(`"source":"script"`)) }
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	for i := 0; i < 10; i++ {
		if _, err := e.store.Put("print", "old"+strconv.Itoa(i), "POST", "/v1/prints", map[string]any{"key": i}, srv.url, "old", ""); err != nil {
			t.Fatal(err)
		}
	}
	setBudget(t, 3500*time.Millisecond)
	started := time.Now()
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if took := time.Since(started); took > hookBudget {
		t.Errorf("took %v, budget %v", took, hookBudget)
	}
	bodies := srv.bodies(t)
	if len(bodies) != 2 || bodies[0]["source"] != nil || bodies[1]["source"] != "script" {
		t.Errorf("sent %v", bodies)
	}
	if left := len(e.items(t)); left != 10 {
		t.Errorf("%d items left, want the 10 older ones", left)
	}
}

func TestAStalledPrintEndsWithinTheBudget(t *testing.T) {
	srv := newHookServer(t)
	srv.hold = holdAll
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	setBudget(t, 500*time.Millisecond)
	started := time.Now()
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if took := time.Since(started); took > hookBudget+time.Second {
		t.Errorf("took %v with a %v budget", took, hookBudget)
	}
	if len(srv.paths()) != 1 || len(e.items(t)) != 1 {
		t.Errorf("requests %v, items %d", srv.paths(), len(e.items(t)))
	}
}

func TestAHeldOutboxLockEndsWithinTheBudget(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	held, err := fsx.TryLock(filepath.Join(state.OutboxDir(), ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Unlock() })
	setBudget(t, 500*time.Millisecond)
	started := time.Now()
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if took := time.Since(started); took > hookBudget+time.Second {
		t.Errorf("took %v with a %v budget", took, hookBudget)
	}
	if len(srv.paths()) != 0 || len(e.items(t)) != 1 || !strings.Contains(e.logText(), "another Layerdeck process") {
		t.Errorf("requests %v, items %d, log %q", srv.paths(), len(e.items(t)), e.logText())
	}
}

// The waits before the print is saved end by the budget too: Python's
// outbox lock (held by a Python flush) and the outbox's write lock (held
// by another writer) would otherwise take 5 s and 2 s. The one-time
// import ends saveReserve before the deadline, so it never takes the time
// this print needs.
func TestHeldLocksBeforeTheSaveEndWithinTheBudget(t *testing.T) {
	t.Run("Python's outbox lock", func(t *testing.T) {
		srv := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
		py := outbox.PythonDir(config.PythonPath())
		if err := os.MkdirAll(py, 0o700); err != nil {
			t.Fatal(err)
		}
		held, err := fsx.LockForeign(filepath.Join(py, ".lock"), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = held.Unlock() })
		setBudget(t, 500*time.Millisecond)
		started := time.Now()
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if took := time.Since(started); took > hookBudget+time.Second {
			t.Errorf("took %v with a %v budget", took, hookBudget)
		}
		// The import gives up at once (it ends saveReserve before the
		// deadline), so this print is still saved and sent.
		if len(srv.paths()) != 1 || len(e.items(t)) != 0 || !strings.Contains(e.logText(), "the Python outbox was not copied this time") {
			t.Errorf("requests %v, items %d, log %q", srv.paths(), len(e.items(t)), e.logText())
		}
	})
	t.Run("the outbox's write lock", func(t *testing.T) {
		srv := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
		held, err := fsx.TryLock(filepath.Join(state.OutboxDir(), ".put.lock"), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = held.Unlock() })
		setBudget(t, 500*time.Millisecond)
		started := time.Now()
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if took := time.Since(started); took > hookBudget+time.Second {
			t.Errorf("took %v with a %v budget", took, hookBudget)
		}
		if len(srv.paths()) != 0 || !strings.Contains(e.logText(), "could not save print") {
			t.Errorf("requests %v, log %q", srv.paths(), e.logText())
		}
	})
	// The import's two waits share one budget: Python's lock let go late
	// does not start a fresh wait for the write lock.
	t.Run("Python's lock, then the write lock", func(t *testing.T) {
		srv := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
		py := outbox.PythonDir(config.PythonPath())
		if err := os.MkdirAll(py, 0o700); err != nil {
			t.Fatal(err)
		}
		pyHeld, err := fsx.LockForeign(filepath.Join(py, ".lock"), 0)
		if err != nil {
			t.Fatal(err)
		}
		putHeld, err := fsx.TryLock(filepath.Join(state.OutboxDir(), ".put.lock"), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = putHeld.Unlock() })
		setBudget(t, time.Second)
		released := time.AfterFunc(800*time.Millisecond, func() { _ = pyHeld.Unlock() })
		t.Cleanup(func() {
			if released.Stop() { // not fired: let go here
				_ = pyHeld.Unlock()
			}
		})
		started := time.Now()
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		// Two separate waits would start the write-lock wait afresh at 800 ms
		// and run to about 1.8 s.
		if took := time.Since(started); took > hookBudget+400*time.Millisecond {
			t.Errorf("took %v with a %v budget", took, hookBudget)
		}
		if len(srv.paths()) != 0 || !strings.Contains(e.logText(), "the Python outbox was not copied this time") {
			t.Errorf("requests %v, log %q", srv.paths(), e.logText())
		}
	})
}

// The write lock taken after a send (to remove the sent item) ends by the
// budget too: another writer that holds .put.lock through the send cannot
// add PutWait on top. The print went; its item stays and its next send is
// answered "already recorded".
func TestAWriteLockHeldThroughTheSendEndsWithinTheBudget(t *testing.T) {
	srv := newHookServer(t)
	locks := make(chan *fsx.Lock, 1)
	srv.hold = func([]byte) bool {
		// Another writer takes .put.lock while the print is on its way, and
		// the server answers late, with about 800 ms of the budget left.
		if l, err := fsx.TryLock(filepath.Join(state.OutboxDir(), ".put.lock"), 0); err == nil {
			locks <- l
		}
		time.Sleep(1200 * time.Millisecond)
		return false
	}
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	t.Cleanup(func() { // registered last, so it runs before the folders go
		select {
		case l := <-locks:
			_ = l.Unlock()
		default:
		}
	})
	setBudget(t, 2*time.Second)
	started := time.Now()
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	// A settle that ignored the deadline would wait the whole PutWait (2 s)
	// after the answer came at 1.2 s: about 3.2 s in all.
	if took := time.Since(started); took > hookBudget+500*time.Millisecond {
		t.Errorf("took %v with a %v budget", took, hookBudget)
	}
	if len(locks) != 1 {
		t.Fatal("the test did not hold the write lock")
	}
	if len(srv.paths()) != 1 || len(e.items(t)) != 1 || !strings.Contains(e.logText(), "could not be removed") {
		t.Errorf("requests %v, items %d, log %q", srv.paths(), len(e.items(t)), e.logText())
	}
}

func TestNothingIsSentWhenThePrintCannotBeSaved(t *testing.T) {
	t.Run("the outbox cannot be written", func(t *testing.T) {
		srv := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
		// A file where the outbox folder should be: no OS lets Put write in it.
		if err := os.MkdirAll(filepath.Dir(state.OutboxDir()), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state.OutboxDir(), []byte("not a folder"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if len(srv.paths()) != 0 || !strings.Contains(e.logText(), "could not save print") {
			t.Errorf("requests %v, log %q", srv.paths(), e.logText())
		}
	})
	t.Run("the write is not synced", func(t *testing.T) {
		srv := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
		old := putItem
		putItem = func(*outbox.Store, string, string, string, string, any, string, string, string) (string, error) {
			return "", errors.New("fsync print.json: input/output error")
		}
		t.Cleanup(func() { putItem = old })
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if len(srv.paths()) != 0 || !strings.Contains(e.logText(), "input/output error") {
			t.Errorf("requests %v, log %q", srv.paths(), e.logText())
		}
	})
}

// TestHelperHook is not a test: TestAPrintIsOnDiskBeforeItIsSent runs this
// binary again with LD_HOOK_GCODE set, and kills it mid-request. The
// child's TestMain gave it a fresh temp home, so it takes the parent's
// folders from LD_HOOK_* first.
func TestHelperHook(t *testing.T) {
	path := os.Getenv("LD_HOOK_GCODE")
	if path == "" {
		t.Skip("helper process only")
	}
	for _, name := range []string{"XDG_STATE_HOME", "LOCALAPPDATA", "HOME", "USERPROFILE", "XDG_RUNTIME_DIR", "LAYERDECK_LOG"} {
		t.Setenv(name, os.Getenv("LD_HOOK_"+name))
	}
	defer config.SetPath(os.Getenv("LD_HOOK_CONFIG"))()
	os.Exit(Main([]string{path}, io.Discard, io.Discard))
}

func TestAPrintIsOnDiskBeforeItIsSent(t *testing.T) {
	srv := newHookServer(t)
	srv.hold = holdAll
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHook$")
	cmd.Env = append(os.Environ(), "LD_HOOK_GCODE="+recordedSlice, "LD_HOOK_CONFIG="+config.Path())
	for _, name := range []string{"XDG_STATE_HOME", "LOCALAPPDATA", "HOME", "USERPROFILE", "XDG_RUNTIME_DIR", "LAYERDECK_LOG"} {
		cmd.Env = append(cmd.Env, "LD_HOOK_"+name+"="+os.Getenv(name))
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-srv.started:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("the hook sent nothing")
	}
	_ = cmd.Process.Kill() // killed with its request in flight
	_ = cmd.Wait()
	if items := e.items(t); len(items) != 1 || items[0].Kind != "print" || !strings.Contains(string(items[0].Body), `"source":"script"`) {
		t.Errorf("items %+v", items)
	}
}

func TestTheBodyIsSentAsCompactJSON(t *testing.T) {
	srv := newHookServer(t)
	newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	runHook(recordedSlice)
	r := srv.request(0)
	var compact bytes.Buffer
	_ = json.Compact(&compact, r.raw)
	if !bytes.Equal(compact.Bytes(), r.raw) || r.header.Get("Content-Length") != strconv.Itoa(len(r.raw)) {
		t.Errorf("Content-Length %s for %d bytes", r.header.Get("Content-Length"), len(r.raw))
	}
}

// Python 1.6.12 sends estimated_g as NaN for a slot whose grams are not a
// number. The hook saves and sends the bytes Encode makes, NaN and all:
// what the server receives is Encode's output for the print, with
// sliced_at from a frozen clock.
func TestAPrintWithNaNReachesTheServerByteForByte(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	frozen := time.Date(2026, 12, 2, 18, 30, 0, 0, time.UTC)
	oldNow, oldBuild := now, build
	now = func() time.Time { return frozen }
	build = func(path string) (Body, *gcode.FlushEstimate, error) {
		body, est, err := Build(path)
		if err == nil && len(body.Consumptions) > 0 {
			body.Consumptions[0].EstimatedG = math.NaN()
		}
		return body, est, err
	}
	t.Cleanup(func() { now, build = oldNow, oldBuild })
	body, _, err := build(recordedSlice)
	if err != nil || len(body.Consumptions) == 0 {
		t.Fatalf("the fixture has no consumption: %v", err)
	}
	want := FitBody(body)
	want.SlicedAt = "2026-12-02T18:30:00Z"
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := srv.all(); len(got) != 1 || !bytes.Equal(got[0].raw, Encode(want)) || !bytes.Contains(got[0].raw, []byte(`"estimated_g":NaN`)) {
		t.Fatalf("sent %d requests; want Encode's bytes with NaN: %.200s", len(got), Encode(want))
	}
	if len(e.items(t)) != 0 {
		t.Errorf("%d items left", len(e.items(t)))
	}
}

func TestDryRunPrintsThePayloadAsPythonAndSavesNothing(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	body, _, err := Build(recordedSlice)
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := runHook(recordedSlice, "--dry-run")
	if code != 0 || out != string(EncodeIndent(body))+"\n" || strings.Contains(out, "sliced_at") || len(srv.paths()) != 0 || len(e.items(t)) != 0 {
		t.Errorf("exit %d, posted %v, stdout %.80q", code, srv.paths(), out)
	}
}

func TestAnUnwritableLogStillExitsZeroAndLeavesTheGCode(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	t.Setenv("LAYERDECK_LOG", filepath.Join(e.logPath, "nope", "log.txt"))
	before, _ := os.ReadFile(recordedSlice)
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if after, _ := os.ReadFile(recordedSlice); !bytes.Equal(before, after) {
		t.Fatal("the G-code must never be touched")
	}
}

const linkStarted = `{"code":"ABCD2345","claim_secret":"s3cret","verify_url":"http://web/link?code=ABCD2345","expires_at":"2026-08-29T12:00:00Z"}`

func TestTheFirstRunStartsALinkAndKeepsThePrint(t *testing.T) {
	srv := newHookServer(t, hookReply{201, linkStarted}, hookReply{202, `{"status":"pending"}`})
	e := newHookEnv(t, &config.Config{Server: srv.url})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !reflect.DeepEqual(*e.opened, []string{"http://web/link?code=ABCD2345"}) {
		t.Errorf("opened %v", *e.opened)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/start", "/v1/link/claim"}) {
		t.Errorf("requests %v", srv.paths())
	}
	if saved := loadConfig(t); saved.PendingLink == nil || saved.PendingLink.Code != "ABCD2345" || saved.Token != "" {
		t.Errorf("saved %+v", saved)
	}
	if len(e.items(t)) != 1 || !strings.Contains(strings.ToLower(e.logText()), "approve") {
		t.Errorf("items %d, log %q", len(e.items(t)), e.logText())
	}
}

func TestTheLinkCommandFailsLoudly(t *testing.T) {
	// link is the path a person or an agent asked for: unlike the hook it
	// may fail, with a non-zero exit.
	newHookEnv(t, &config.Config{Server: freeServerURL(t)})
	if code, _, stderr := runHook("--link"); code != 1 || !strings.Contains(stderr, "link failed") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

func TestThePreviewFlagWritesThePNGAndPostsNothing(t *testing.T) {
	srv := newHookServer(t)
	newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	out := filepath.Join(t.TempDir(), "out.png")
	code, _, stderr := runHook(fixturePath(filepath.Join("parity", "bambu_like_10.gcode")), "--preview", out)
	if code != 0 || !strings.Contains(stderr, "rendered") || len(srv.paths()) != 0 {
		t.Fatalf("exit %d, stderr %q, posted %v", code, stderr, srv.paths())
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if cfg, err := png.DecodeConfig(f); err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Errorf("PNG %dx%d, %v", cfg.Width, cfg.Height, err)
	}
	if code, _, _ := runHook(writeGCode(t, "G28\n"), "--preview", out); code != 1 {
		t.Errorf("nothing to draw gave exit %d", code)
	}
}

func TestThePreviewNeverOverwritesTheGCode(t *testing.T) {
	newHookEnv(t, nil)
	src, err := os.ReadFile(fixturePath(filepath.Join("parity", "bambu_like_10.gcode")))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	slice := filepath.Join(dir, "plate.gcode")
	if err := os.WriteFile(slice, src, 0o600); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(src)
	outs := map[string]string{"the same path": slice}
	if err := os.Symlink(slice, filepath.Join(dir, "link.png")); err == nil {
		outs["a symlink"] = filepath.Join(dir, "link.png")
	} else if runtime.GOOS != "windows" {
		t.Fatal(err)
	}
	if err := os.Link(slice, filepath.Join(dir, "hard.png")); err != nil {
		t.Fatal(err)
	}
	outs["a hard link"] = filepath.Join(dir, "hard.png")
	for name, out := range outs {
		code, _, stderr := runHook(slice, "--preview", out)
		got, err := os.ReadFile(slice)
		if err != nil || sha256.Sum256(got) != want {
			t.Fatalf("%s: the G-code changed (%v)", name, err)
		}
		if code != 1 || !strings.Contains(stderr, "is the G-code itself") {
			t.Errorf("%s: exit %d, stderr %q", name, code, stderr)
		}
	}
}

func TestTheFlushFlagPrintsTheEstimate(t *testing.T) {
	newHookEnv(t, nil)
	code, out, _ := runHook(fixturePath(filepath.Join("parity", "flush_changes.gcode")), "--flush")
	if code != 0 || !strings.HasPrefix(out, "flush estimate: about 1.3 g goes to purging") {
		t.Errorf("exit %d, stdout %q", code, out)
	}
	if code, _, _ := runHook(filepath.Join(t.TempDir(), "missing.gcode"), "--flush"); code != 1 {
		t.Errorf("a missing file gave exit %d", code)
	}
}

func TestThePreviewIsPostedWithThePrint(t *testing.T) {
	srv := newHookServer(t)
	newHookEnv(t, &config.Config{Server: srv.url, Token: "mat_abc"})
	runHook(fixturePath(filepath.Join("parity", "thumbnails_mixed.gcode")))
	var body struct {
		Preview struct {
			ContentType string `json:"content_type"`
			Kind        string `json:"kind"`
			DataB64     string `json:"data_b64"`
		} `json:"preview"`
	}
	if err := json.Unmarshal(srv.request(0).raw, &body); err != nil {
		t.Fatal(err)
	}
	raw, _ := base64.StdEncoding.DecodeString(body.Preview.DataB64)
	if body.Preview.Kind != "thumbnail" || body.Preview.ContentType != "image/png" || !bytes.HasPrefix(raw, []byte("\x89PNG")) {
		t.Errorf("preview %s %s", body.Preview.Kind, body.Preview.ContentType)
	}
}

func TestWithoutAPathTheHookPrintsUsageAndSucceeds(t *testing.T) {
	newHookEnv(t, nil)
	if code, _, stderr := runHook(); code != 0 || !strings.Contains(stderr, "usage:") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

func TestAUsageErrorWithAGCodePathStillExitsZero(t *testing.T) {
	e := newHookEnv(t, nil)
	if code, _, _ := runHook(recordedSlice, "--bogus"); code != 0 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(e.logText(), "unknown option --bogus") {
		t.Errorf("log %q", e.logText())
	}
	for _, args := range [][]string{{"--bogus"}, {"--unknown", "foo"}} {
		if code, _, _ := runHook(args...); code != 2 {
			t.Errorf("%q without a path: exit %d, want 2", args, code)
		}
	}
}

func TestAPanicStillExitsZero(t *testing.T) {
	e := newHookEnv(t, &config.Config{Server: freeServerURL(t), Token: "tok"})
	old := build
	build = func(string) (Body, *gcode.FlushEstimate, error) { panic("boom") }
	defer func() { build = old }()
	if code, _, _ := runHook(recordedSlice); code != 0 || !strings.Contains(e.logText(), "boom") {
		t.Errorf("exit %d, log %q", code, e.logText())
	}
}

func TestAServerChangeDropsTheTokenSavesThenClearsTheState(t *testing.T) {
	e := newHookEnv(t, &config.Config{Server: "https://old.example", Token: "old_tok",
		PendingLink: &config.PendingLink{Code: "OLD", ClaimSecret: "s"}})
	if _, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://old.example", "k", ""); err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.Entry{From: history.FromPrinter, Title: "old account's print"}); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runHook("--server", "http://localhost:8080", recordedSlice, "--flush"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	saved := loadConfig(t)
	if saved.ServerOrDefault() != "http://localhost:8080" || saved.Token != "" || saved.PendingLink != nil {
		t.Errorf("saved %+v", saved)
	}
	if len(e.items(t)) != 0 || !strings.Contains(e.logText(), "1 saved items for https://old.example dropped") {
		t.Errorf("items %d, log %q", len(e.items(t)), e.logText())
	}
	// The history was the old account's.
	if entries, err := history.Read(); err != nil || len(entries) != 0 {
		t.Errorf("history after the server change: %+v, %v", entries, err)
	}
}

func TestTheSameServerKeepsTheTokenAndTheState(t *testing.T) {
	e := newHookEnv(t, &config.Config{Server: "https://api.example", Token: "tok"})
	if _, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://api.example", "k", ""); err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.Entry{From: history.FromPrinter, Title: "kept"}); err != nil {
		t.Fatal(err)
	}
	// The default port written out is the same server, not a reason to
	// drop the token and clear the queue.
	for _, same := range []string{"HTTPS://API.example/", "https://api.example:443", "https://API.EXAMPLE:443/"} {
		runHook("--server", same, recordedSlice, "--flush")
		if saved := loadConfig(t); saved.Token != "tok" || len(e.items(t)) != 1 {
			t.Errorf("--server %s: saved %+v, items %d", same, saved, len(e.items(t)))
		}
		if entries, _ := history.Read(); len(entries) != 1 {
			t.Errorf("--server %s: the history has %d entries, want 1", same, len(entries))
		}
	}
}

// An address that cannot be used changes nothing at all: the config and
// the queue keep every byte, and nothing is sent.
func TestAnInvalidServerSwitchKeepsTheConfigAndTheQueue(t *testing.T) {
	old := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: old.url, Token: "tok"})
	item, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, old.url, "k", "")
	if err != nil {
		t.Fatal(err)
	}
	configBefore, _ := os.ReadFile(config.Path())
	itemBefore, _ := os.ReadFile(item)
	for _, server := range []string{"https://", "https:///v1", "https://u:pw@new.example", "https://new.example/?x=1",
		"https://new.example/#f", "https://new.example:99999", "http://new.example"} {
		code, _, stderr := runHook("--server", server, recordedSlice)
		if code != 0 || !strings.Contains(stderr, "is not used") || strings.Contains(stderr, "pw@") {
			t.Errorf("--server %s: exit %d, stderr %q", server, code, stderr)
		}
		if after, _ := os.ReadFile(config.Path()); !bytes.Equal(configBefore, after) {
			t.Errorf("--server %s changed the config:\n%s", server, after)
		}
		if after, _ := os.ReadFile(item); !bytes.Equal(itemBefore, after) || len(e.items(t)) != 1 {
			t.Errorf("--server %s changed the queue: %d items", server, len(e.items(t)))
		}
	}
	if len(old.paths()) != 0 {
		t.Errorf("requests %v", old.paths())
	}
}

// A config that cannot be read stops every run that would act on it: its
// fallback is the default server with no credentials. The config and the
// queue keep every byte.
func TestABrokenConfigStopsEveryRunThatWouldChangeIt(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, nil)
	item, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, srv.url, "k", "")
	if err != nil {
		t.Fatal(err)
	}
	broken := []byte(`{"version":2,"server":"` + srv.url + `","token":"tok","printers":"invalid"}`)
	if err := os.WriteFile(config.Path(), broken, 0o600); err != nil {
		t.Fatal(err)
	}
	itemBefore, _ := os.ReadFile(item)
	for _, args := range [][]string{
		{"--server", "http://localhost:8080", recordedSlice},
		{"--link"},
		{"--link", "--server", "http://localhost:8080"},
		{recordedSlice},
		// --server saves the config, so --flush and --preview do not excuse it.
		{"--server", "http://localhost:8080", recordedSlice, "--flush"},
	} {
		code, _, stderr := runHook(args...)
		want := 1
		if PathGiven(args) {
			want = 0
		}
		if code != want || !strings.Contains(stderr, "nothing was saved or sent") {
			t.Errorf("%q: exit %d, stderr %q", args, code, stderr)
		}
		if after, _ := os.ReadFile(config.Path()); !bytes.Equal(broken, after) {
			t.Errorf("%q rewrote the config:\n%s", args, after)
		}
		if after, _ := os.ReadFile(item); !bytes.Equal(itemBefore, after) || len(e.items(t)) != 1 {
			t.Errorf("%q changed the queue: %d items", args, len(e.items(t)))
		}
	}
	if len(srv.paths()) != 0 || len(*e.opened) != 0 {
		t.Errorf("requests %v, opened %v", srv.paths(), *e.opened)
	}
	if code, out, _ := runHook(recordedSlice, "--dry-run"); code != 0 || !strings.Contains(out, `"source": "script"`) {
		t.Errorf("--dry-run needs no config: exit %d, stdout %.60q", code, out)
	}
}

// XDG_CONFIG_HOME and XDG_STATE_HOME set alike make one folder: the Go
// config, Python's config.json and Python's outbox (which is then this
// outbox too) sit with the state. A server switch clears none of them.
func TestAServerSwitchKeepsPythonsFilesWhenTheFoldersCoincide(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the XDG folders decide both places only on Linux")
	}
	e := newHookEnv(t, nil)
	base := filepath.Join(t.TempDir(), "xdg")
	t.Setenv("XDG_CONFIG_HOME", base)
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("LAYERDECK_CONFIG", "")
	t.Cleanup(config.SetPath(filepath.Join(base, "layerdeck", config.FileName)))
	if err := config.Save(config.Config{Server: "https://old.example", Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	python := []byte(`{"server":"https://old.example","token":"python"}`)
	if err := os.WriteFile(config.PythonPath(), python, 0o600); err != nil {
		t.Fatal(err)
	}
	if outbox.PythonDir(config.PythonPath()) != state.OutboxDir() {
		t.Fatalf("the folders do not coincide: %s and %s", outbox.PythonDir(config.PythonPath()), state.OutboxDir())
	}
	store := outbox.New(state.OutboxDir(), e.store.Client)
	item, err := store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://old.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runHook("--server", "http://localhost:8080", recordedSlice, "--flush"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if saved := loadConfig(t); saved.ServerOrDefault() != "http://localhost:8080" || saved.Token != "" {
		t.Errorf("saved %+v", saved)
	}
	if raw, _ := os.ReadFile(config.PythonPath()); !bytes.Equal(raw, python) {
		t.Errorf("Python's config became %s", raw)
	}
	if _, err := os.Stat(item); err != nil {
		t.Errorf("Python's queued item was removed: %v", err)
	}
}

func TestDryRunNeverSavesTheServerOrClearsTheState(t *testing.T) {
	t.Run("a print", func(t *testing.T) {
		e := newHookEnv(t, &config.Config{Server: "https://old.example", Token: "old_tok"})
		if _, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://old.example", "k", ""); err != nil {
			t.Fatal(err)
		}
		if code, _, _ := runHook("--server", "http://localhost:8080", recordedSlice, "--dry-run"); code != 0 {
			t.Fatalf("exit %d", code)
		}
		if saved := loadConfig(t); saved.ServerOrDefault() != "https://old.example" || saved.Token != "old_tok" {
			t.Errorf("saved %+v", saved)
		}
		if len(e.items(t)) != 1 || !strings.Contains(e.logText(), "for this run only") {
			t.Errorf("items %d, log %q", len(e.items(t)), e.logText())
		}
	})
	// link saves the config, so a dry run never reaches it: the new
	// server's copy, without the token and token_file, would be saved.
	t.Run("link", func(t *testing.T) {
		old, other := newHookServer(t), newHookServer(t)
		tokenFile := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenFile, []byte("tokA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		newHookEnv(t, &config.Config{Server: old.url, TokenFile: tokenFile})
		before, err := os.ReadFile(config.Path())
		if err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runHook("--link", "--server", other.url, "--dry-run")
		if code != 2 || !strings.Contains(stderr, "--dry-run is for a print only") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
		if after, _ := os.ReadFile(config.Path()); !bytes.Equal(before, after) {
			t.Errorf("the config changed:\n%s\nbecame\n%s", before, after)
		}
		if raw, _ := os.ReadFile(tokenFile); string(raw) != "tokA\n" {
			t.Errorf("the token file became %q", raw)
		}
		if len(old.paths())+len(other.paths()) != 0 {
			t.Errorf("requests %v and %v", old.paths(), other.paths())
		}
	})
}

func TestAnInsecureServerIsRefusedAndNothingChanges(t *testing.T) {
	e := newHookEnv(t, &config.Config{Server: "https://api.example", Token: "tok"})
	runHook("--server", "http://layerdeck.example", recordedSlice, "--flush")
	if saved := loadConfig(t); saved.ServerOrDefault() != "https://api.example" || saved.Token != "tok" {
		t.Errorf("saved %+v", saved)
	}
	if !strings.Contains(e.logText(), "use https") {
		t.Errorf("log %q", e.logText())
	}
}

// A --server that is not used stops the run: nothing goes to the old
// server. link and listen exit 1; the slicer's call exits 0 and sends
// nothing.
func TestARefusedServerStopsTheRun(t *testing.T) {
	t.Run("link to plain http on another machine", func(t *testing.T) {
		old := newHookServer(t)
		newHookEnv(t, &config.Config{Server: old.url})
		code, _, stderr := runHook("--link", "--server", "http://other.example")
		if code != 1 || !strings.Contains(stderr, "https") || len(old.paths()) != 0 {
			t.Errorf("exit %d, stderr %q, requests %v", code, stderr, old.paths())
		}
	})
	t.Run("link with a read-only config", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file modes")
		}
		old := newHookServer(t)
		tokenFile := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenFile, []byte("tokA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		newHookEnv(t, &config.Config{Server: old.url, TokenFile: tokenFile})
		if err := os.Chmod(config.Path(), 0o400); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(config.Path())
		if err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runHook("--link", "--server", "https://new.example")
		if code != 1 || !strings.Contains(stderr, "read-only") || len(old.paths()) != 0 {
			t.Errorf("exit %d, stderr %q, requests %v", code, stderr, old.paths())
		}
		if raw, _ := os.ReadFile(tokenFile); string(raw) != "tokA\n" {
			t.Errorf("the token file became %q", raw)
		}
		if after, _ := os.ReadFile(config.Path()); !bytes.Equal(before, after) {
			t.Error("the read-only config was written")
		}
	})
	t.Run("the slicer's call", func(t *testing.T) {
		old := newHookServer(t)
		e := newHookEnv(t, &config.Config{Server: old.url, Token: "tok"})
		code, _, stderr := runHook("--server", "http://layerdeck.example", recordedSlice)
		if code != 0 || !strings.Contains(stderr, "https") || len(old.paths()) != 0 || len(e.items(t)) != 0 {
			t.Errorf("exit %d, stderr %q, requests %v, items %d", code, stderr, old.paths(), len(e.items(t)))
		}
	})
}

func TestTheSecondServerNeverGetsTheFirstServersToken(t *testing.T) {
	check := func(t *testing.T, first, second *hookServer) {
		t.Helper()
		if len(first.paths()) != 0 {
			t.Errorf("the first server got %v", first.paths())
		}
		for _, r := range second.all() {
			if strings.Contains(r.header.Get("Authorization"), "tokA") || bytes.Contains(r.raw, []byte("tokA")) {
				t.Errorf("the second server got the first server's token: %s %v", r.path, r.header)
			}
		}
	}
	t.Run("in the config", func(t *testing.T) {
		first, second := newHookServer(t), newHookServer(t)
		newHookEnv(t, &config.Config{Server: first.url, Token: "tokA"})
		if code, _, _ := runHook("--server", second.url, recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		check(t, first, second)
	})
	t.Run("in a token file", func(t *testing.T) {
		first, second := newHookServer(t), newHookServer(t)
		tokenFile := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenFile, []byte("tokA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		e := newHookEnv(t, &config.Config{Server: first.url, TokenFile: tokenFile})
		if code, _, _ := runHook("--server", second.url, recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		check(t, first, second)
		if raw, _ := os.ReadFile(tokenFile); string(raw) != "tokA\n" {
			t.Errorf("the token file was changed: %q", raw)
		}
		if loadConfig(t).TokenFile != "" || !strings.Contains(e.logText(), "token_file "+tokenFile) {
			t.Errorf("token_file %q, log %q", loadConfig(t).TokenFile, e.logText())
		}
	})
}

// A sentinel token and a sentinel password go through every way out the
// hook has: the log, stdout and stderr, saved and rejected items.
func TestSecretsNeverLeaveTheHook(t *testing.T) {
	const sentinel = "mat_SENTINEL_7f3a"
	noSentinel := func(t *testing.T, where, text string) {
		t.Helper()
		if strings.Contains(text, sentinel) {
			t.Errorf("%s holds the secret: %q", where, text)
		}
	}
	t.Run("a refused print echoes the token", func(t *testing.T) {
		srv := newHookServer(t, hookReply{422, `{"error":{"message":"bad token ` + sentinel + `"},"token":"` + sentinel + `"}`})
		e := newHookEnv(t, &config.Config{Server: srv.url, Token: sentinel})
		_, out, errOut := runHook(recordedSlice)
		noSentinel(t, "stdout", out)
		noSentinel(t, "stderr", errOut)
		noSentinel(t, "the log", e.logText())
		err := filepath.WalkDir(state.Dir(), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			noSentinel(t, path, string(raw))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(e.store.RejectedFiles()) != 1 {
			t.Errorf("rejected %v", e.store.RejectedFiles())
		}
		// What a later command prints about the queue.
		var list, listErr bytes.Buffer
		outbox.Command(context.Background(), nil, e.store, srv.url, sentinel, &list, &listErr)
		noSentinel(t, "layerdeck outbox", list.String()+listErr.String())
	})
	// A server address that carries credentials is refused: it would be
	// stored in the config and in every queued item, and shown.
	t.Run("a server address with a password", func(t *testing.T) {
		e := newHookEnv(t, &config.Config{Server: "https://api.example", Token: "tok"})
		before, _ := os.ReadFile(config.Path())
		server := strings.Replace(freeServerURL(t), "http://", "http://user:"+sentinel+"@", 1)
		code, out, errOut := runHook("--server", server, recordedSlice)
		noSentinel(t, "stdout", out)
		noSentinel(t, "stderr", errOut)
		noSentinel(t, "the log", e.logText())
		if code != 0 || !strings.Contains(errOut, "user name or password") || len(e.items(t)) != 0 {
			t.Errorf("exit %d, stderr %q, items %d", code, errOut, len(e.items(t)))
		}
		if after, _ := os.ReadFile(config.Path()); !bytes.Equal(before, after) {
			t.Errorf("the config changed: %s", after)
		}
	})
}

func TestTheReasonIsBoundedAndHasNoCredentials(t *testing.T) {
	long := errors.New("dial https://me:pw@host/x?Authorization=Bearer abc " + strings.Repeat("x", 1000))
	got := reason(long)
	if strings.Contains(got, "pw@") || strings.Contains(got, "Bearer abc") || len([]rune(got)) > reasonMax+1 {
		t.Errorf("reason %q", got)
	}
}

func TestARunningDaemonIsPokedAndSendsThePrint(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	daemon := controltest.Start(t) // the pipe on Windows
	// The fake daemon drains the outbox on each poke, as the phase 2 daemon
	// will, before it answers.
	daemon.OnPoke(func() {
		e.store.Flush(context.Background(), outbox.FlushOptions{Server: srv.url, Token: "tok"})
	})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if daemon.Pokes() != 1 || !reflect.DeepEqual(srv.paths(), []string{"/v1/prints"}) || len(e.items(t)) != 0 {
		t.Errorf("pokes %d, requests %v, items %d", daemon.Pokes(), srv.paths(), len(e.items(t)))
	}
	if !strings.Contains(e.logText(), "the background service sends it") {
		t.Errorf("log %q", e.logText())
	}
}

func TestNeedsConfig(t *testing.T) {
	cases := []struct {
		opts Options
		want bool
	}{
		{Options{GCode: "a.gcode"}, true},
		{Options{Link: true}, true},
		{Options{Listen: true}, true},
		{Options{Server: "https://api.example"}, true},
		{Options{Server: "https://api.example", GCode: "a.gcode", Flush: true}, true},
		{Options{Server: "https://api.example", GCode: "a.gcode", Preview: "o.png"}, true},
		{Options{Server: "https://api.example", GCode: "a.gcode", DryRun: true}, false},
		{Options{GCode: "a.gcode", Flush: true}, false},
		{Options{GCode: "a.gcode", Preview: "o.png"}, false},
		{Options{GCode: "a.gcode", DryRun: true}, false},
		{Options{}, false},
	}
	for _, c := range cases {
		if got := needsConfig(c.opts); got != c.want {
			t.Errorf("needsConfig(%+v) = %v, want %v", c.opts, got, c.want)
		}
	}
}

// A panic outside the send is logged before the log is closed, and the
// slicer's call still exits 0.
func TestAPanicBeforeTheSendIsLoggedAndExitsZero(t *testing.T) {
	e := newHookEnv(t, nil)
	old := build
	build = func(string) (Body, *gcode.FlushEstimate, error) { panic("boom") }
	defer func() { build = old }()
	if code, _, _ := runHook(recordedSlice, "--flush"); code != 0 || !strings.Contains(e.logText(), "unexpected failure") || !strings.Contains(e.logText(), "boom") {
		t.Errorf("exit %d, log %q", code, e.logText())
	}
}

// The link and the client return their causes bare ("HTTP 404", a context
// error): what the hook says names the server, the cause and the fix.
func TestAFailedLinkNamesTheServerTheCauseAndTheFix(t *testing.T) {
	t.Run("the server does not know the link", func(t *testing.T) {
		srv := newHookServer(t, hookReply{404, `{}`})
		e := newHookEnv(t, &config.Config{Server: srv.url})
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		log := e.logText()
		if !strings.Contains(log, "saved print") || !strings.Contains(log, "HTTP 404") || !strings.Contains(log, srv.url) ||
			!strings.Contains(log, hint.Command("link", "--server", "URL")) || strings.Contains(log, "could not reach") {
			t.Errorf("log %q", log)
		}
		if len(e.items(t)) != 1 {
			t.Errorf("%d items", len(e.items(t)))
		}
	})
	t.Run("the link command", func(t *testing.T) {
		srv := newHookServer(t, hookReply{503, `{}`})
		newHookEnv(t, &config.Config{Server: srv.url})
		code, _, stderr := runHook("--link")
		if code != 1 || !strings.Contains(stderr, "link failed") || !strings.Contains(stderr, "HTTP 503") ||
			!strings.Contains(stderr, srv.url) || !strings.Contains(stderr, "try again") {
			t.Errorf("exit %d, stderr %q", code, stderr)
		}
	})
	t.Run("the server does not answer in time", func(t *testing.T) {
		srv := newHookServer(t)
		srv.hold = holdAll
		e := newHookEnv(t, &config.Config{Server: srv.url, PendingLink: &config.PendingLink{Code: "ABC", ClaimSecret: "s"}})
		setBudget(t, 500*time.Millisecond)
		if code, _, _ := runHook(recordedSlice); code != 0 {
			t.Fatalf("exit %d", code)
		}
		log := e.logText()
		if !strings.Contains(log, "did not answer in time") || !strings.Contains(log, srv.url) || strings.Contains(log, "context deadline") {
			t.Errorf("log %q", log)
		}
		if len(e.items(t)) != 1 {
			t.Errorf("%d items", len(e.items(t)))
		}
	})
}

func TestARequestReasonNamesTheServerTheCauseAndTheFix(t *testing.T) {
	const server = "https://api.example"
	cases := map[string][]string{
		"HTTP 401 ": {hint.RejectedToken()},
		"HTTP 429 ": {"https://api.example", "429", "try again"},
		"HTTP 410 ": {"https://api.example", "410", hint.Command("link", "--server", "URL")},
		"HTTP 500 ": {"https://api.example", "500", "try again"},
		"HTTP 418 ": {"https://api.example", "418", "check"},
	}
	for name, wants := range cases {
		status, _ := strconv.Atoi(strings.Fields(name)[1])
		got := requestReason(&api.HTTPError{Status: status}, server)
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s gave %q, want %q in it", name, got, want)
			}
		}
	}
	for _, err := range []error{context.DeadlineExceeded, context.Canceled, errors.New("disk full")} {
		got := requestReason(err, server)
		if strings.Contains(got, "context ") || got == "" {
			t.Errorf("%v gave %q", err, got)
		}
	}
	if got := requestReason(context.DeadlineExceeded, server); !strings.Contains(got, "https://api.example") || !strings.Contains(got, "try again") {
		t.Errorf("deadline gave %q", got)
	}
}

// A panic value may carry an address with a password or a bearer token (a
// library's error text): neither reaches the log, from either recover.
func TestAPanicValueNeverPutsASecretInTheLog(t *testing.T) {
	const value = "boom https://u:pw@h.example/x Authorization: Bearer SENTINEL"
	for name, args := range map[string][]string{
		"in the send (submitSafely)": {recordedSlice},
		"before it (Main)":           {recordedSlice, "--flush"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHookEnv(t, &config.Config{Server: freeServerURL(t), Token: "tok"})
			old := build
			build = func(string) (Body, *gcode.FlushEstimate, error) { panic(value) }
			defer func() { build = old }()
			code, out, errOut := runHook(args...)
			text := e.logText()
			if code != 0 || !strings.Contains(text, "unexpected failure") || !strings.Contains(text, "boom") {
				t.Errorf("exit %d, log %q", code, text)
			}
			for _, secret := range []string{"SENTINEL", "pw@", "u:pw"} {
				if strings.Contains(text+out+errOut, secret) {
					t.Errorf("%q reached the log or the output: %q", secret, text)
				}
			}
		})
	}
}

// The wait for the write lock at a --server switch ends by the hook's
// budget too: another writer that holds .put.lock cannot push the slicer's
// step past it. The switch is not made, and nothing is sent.
func TestAServerSwitchWaitsForTheWriteLockOnlyWithinTheBudget(t *testing.T) {
	old := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: old.url, Token: "tok"})
	if _, err := e.store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, old.url, "k", ""); err != nil {
		t.Fatal(err)
	}
	held, err := fsx.TryLock(filepath.Join(state.OutboxDir(), ".put.lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = held.Unlock() })
	before, _ := os.ReadFile(config.Path())
	setBudget(t, 300*time.Millisecond)
	started := time.Now()
	code, _, stderr := runHook("--server", "http://localhost:8080", recordedSlice)
	// An uncapped wait would be switchWait: 2 s.
	if took := time.Since(started); took > hookBudget+700*time.Millisecond {
		t.Errorf("took %v with a %v budget", took, hookBudget)
	}
	if code != 0 || !strings.Contains(stderr, "is not used") || !strings.Contains(stderr, "busy") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
	if after, _ := os.ReadFile(config.Path()); !bytes.Equal(before, after) {
		t.Errorf("the config changed:\n%s", after)
	}
	if len(old.paths()) != 0 || len(e.items(t)) != 1 {
		t.Errorf("requests %v, items %d", old.paths(), len(e.items(t)))
	}
}

// A daemon that holds the socket but does not take the poke in time is
// named in the log with the error, and the hook sends the print itself,
// within the poke's bound, and exits 0.
func TestAPokeThatFailsIsLoggedAndTheHookSendsItself(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	daemon := controltest.Start(t)
	release := make(chan struct{})
	daemon.OnPoke(func() { <-release })
	defer close(release)
	began := time.Now()
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the hook took %s", took)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/prints"}) || len(e.items(t)) != 0 {
		t.Errorf("requests %v, items %d", srv.paths(), len(e.items(t)))
	}
	log := e.logText()
	if !strings.Contains(log, "the Layerdeck daemon did not take the poke") || !strings.Contains(log, "doctor") {
		t.Errorf("log %q", log)
	}
}

// No daemon at all is the usual case before `layerdeck run`: nothing is
// logged about it.
func TestNoDaemonIsNotLogged(t *testing.T) {
	srv := newHookServer(t)
	e := newHookEnv(t, &config.Config{Server: srv.url, Token: "tok"})
	if code, _, _ := runHook(recordedSlice); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if log := e.logText(); strings.Contains(log, "poke") {
		t.Errorf("log %q", log)
	}
}

// The slicer's project, plate and printer names reach the local history
// without the escape sequences they may carry.
func TestTheHistoryGetsTheSlicersTextMadeSafe(t *testing.T) {
	newHookEnv(t, nil)
	body := Body{ProjectName: "box\x1b[2J", PlateName: "plate\x1b]52;c;eA==\x07 1", PrinterModel: "P1S\u202e", GCodeHash: strings.Repeat("a", 64)}
	remember(body, label(body), "/outbox/0001-print-aa.json", config.DefaultServer)
	entries, err := history.Read()
	if err != nil || len(entries) != 1 {
		t.Fatalf("history: %+v, %v", entries, err)
	}
	if h := entries[0]; h.Title != "box[2J plate]52;c;eA== 1" || h.Printer != "P1S" {
		t.Errorf("history entry %q %q", h.Title, h.Printer)
	}
}
