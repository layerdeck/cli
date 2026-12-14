package listen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
)

func useConfig(t *testing.T, cfg config.Config) {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
}

func newListener(t *testing.T, stderr io.Writer) *Listener {
	t.Helper()
	client := api.NewClient("layerdeck/test", netx.Dial())
	l := New(client, outbox.New(filepath.Join(t.TempDir(), "outbox"), client), "layerdeck", "2.0.0", stderr)
	l.Launch = func() launch.Info {
		return launch.Info{Command: "layerdeck listen", Runner: "terminal", PID: 4242, StartedAt: "2026-12-02T08:53:40Z"}
	}
	l.Loop = outbox.LoopOptions{Poll: 20 * time.Millisecond, Every: time.Minute, RetryFirst: time.Minute, MaxBackoff: time.Minute, LockedRetry: time.Second}
	return l
}

// Wait returns true n times, then false.
func waits(n int) func(context.Context, time.Duration) bool {
	var count atomic.Int32
	return func(ctx context.Context, d time.Duration) bool {
		return int(count.Add(1)) <= n && ctx.Err() == nil
	}
}

func TestTheQueryMatchesPython(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden", "stream_query.txt"))
	if err != nil {
		t.Fatal("no query golden: run devbox run -- task parity:golden")
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	info := launch.Info{Command: "layerdeck listen --server https://api.example", Runner: "terminal", PID: 4242, StartedAt: "2026-12-02T08:53:40Z"}
	// Python sent no os or arch; the Go client adds them right after host.
	for i, line := range lines {
		lines[i] = strings.Replace(line, "&host=bench-pi&", "&host=bench-pi&os=linux&arch=arm64&", 1)
	}
	if got := Query("layerdeck", "2.0.0-alpha.1", "bench-pi", "linux", "arm64", info, 3); got != lines[0] {
		t.Errorf("with outbox:\n got  %s\n want %s", got, lines[0])
	}
	if got := Query("layerdeck", "2.0.0-alpha.1", "bench-pi", "linux", "arm64", info, 0); got != lines[1] {
		t.Errorf("without outbox:\n got  %s\n want %s", got, lines[1])
	}
}

func TestTheQueryNamesTheSystem(t *testing.T) {
	for goos, want := range map[string]string{"linux": "linux", "darwin": "macos", "windows": "windows", "freebsd": "freebsd"} {
		if got := OS(goos); got != want {
			t.Errorf("OS(%q) = %q, want %q", goos, got, want)
		}
	}
	q := Query("layerdeck", "2.0.0", "pc", "macos", "arm64", launch.Info{PID: 1}, 0)
	if !strings.HasPrefix(q, "script=layerdeck&version=2.0.0&host=pc&os=macos&arch=arm64&command=&") {
		t.Errorf("query %s", q)
	}
}

func TestATestIsAnsweredAndANewerVersionAnnounced(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	var mu sync.Mutex
	var gets [][2]string
	var replies []map[string]any
	var posts, auths []string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			posts = append(posts, r.URL.Path)
			replies = append(replies, body)
			auths = append(auths, r.Header.Get("Authorization"))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		gets = append(gets, [2]string{r.URL.RequestURI(), r.Header.Get("Authorization")})
		if strings.HasPrefix(r.URL.Path, "/downloads/versions.json") {
			_, _ = io.WriteString(w, `{"scripts":{"layerdeck":{"version":"2.1.0"}}}`)
			return
		}
		hello := fmt.Sprintf(`{"client_id":"c1","versions_url":"%s/downloads/versions.json","downloads_url":"%s/downloads","web_url":"https://www.layerdeck.example"}`, srv.URL, srv.URL)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprintf(w, "event: hello\ndata: %s\n\n: ping\n\nevent: test\ndata: {\"test_id\": \"t1\"}\n\n", hello)
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "tok", Server: srv.URL})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	l := newListener(t, &stderr)
	l.OnTest = cancel
	l.Run(ctx)

	mu.Lock()
	defer mu.Unlock()
	if len(replies) != 1 || posts[0] != "/v1/bridge/tests/t1/reply" || auths[0] != "Bearer tok" {
		t.Fatalf("replies %v to %v with %v", replies, posts, auths)
	}
	if r := replies[0]; r["client_id"] != "c1" || r["script"] != "layerdeck" || r["version"] != "2.0.0" || r["host"] == "" {
		t.Errorf("reply %v", r)
	}
	wantSaid := fmt.Sprintf("layerdeck 2.1.0 is available (you have 2.0.0): %s/downloads\n"+
		"  check the download before you use it: compare its SHA-256 with SHA256SUMS on the release page\n", srv.URL)
	if stderr.String() != wantSaid {
		t.Errorf("stderr %q, want %q", stderr.String(), wantSaid)
	}
	stream := gets[0]
	if !strings.HasPrefix(stream[0], "/v1/bridge/events?script=layerdeck&version=2.0.0&host=") ||
		!strings.Contains(stream[0], "&command=layerdeck+listen&runner=terminal&pid=4242&started_at=2026-12-02T08%3A53%3A40Z") ||
		strings.Contains(stream[0], "outbox=") || stream[1] != "Bearer tok" {
		t.Errorf("stream request %v", stream)
	}
	for _, g := range gets {
		if strings.HasPrefix(g[0], "/downloads/versions.json") && g[1] != "" {
			t.Error("the version check is public and must not carry the token")
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestARemotePlainHTTPServerNeverGetsTheToken(t *testing.T) {
	useConfig(t, config.Config{Token: "tok", Server: "http://layerdeck.example"})
	var stderr bytes.Buffer
	l := newListener(t, &stderr)
	l.Client.HTTP.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a request left the machine")
		return nil, nil
	})
	l.Wait = waits(0)
	l.Run(context.Background())
	if !strings.Contains(stderr.String(), "use https") {
		t.Errorf("stderr %q", stderr.String())
	}
}

func TestNotLinkedIsSaidOnceWithTheCommand(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	useConfig(t, config.Config{})
	var stderr bytes.Buffer
	l := newListener(t, &stderr)
	l.Wait = waits(2)
	l.Run(context.Background())
	want := "this computer is not linked yet. Link it with: /home/me/layerdeck/layerdeck link\n"
	if stderr.String() != want {
		t.Errorf("stderr %q, want it once: %q", stderr.String(), want)
	}
}

func TestARejectedTokenIsSaidOnce(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "stale", Server: srv.URL})
	var stderr bytes.Buffer
	l := newListener(t, &stderr)
	l.Wait = waits(2)
	l.Run(context.Background())
	want := "the server rejected this computer's token (revoked?). Relink with: /home/me/layerdeck/layerdeck link (trying again every few minutes)\n"
	if stderr.String() != want {
		t.Errorf("stderr %q", stderr.String())
	}
}

func TestASilentStreamIsDroppedAndOpenedAgain(t *testing.T) {
	var connects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connects.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done() // then silence
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "tok", Server: srv.URL})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	l := newListener(t, io.Discard)
	l.Silence = 100 * time.Millisecond
	l.Wait = func(ctx context.Context, d time.Duration) bool { return connects.Load() < 2 && ctx.Err() == nil }
	l.Run(ctx)
	if n := connects.Load(); n < 2 {
		t.Errorf("%d connections: a silent stream must be reopened", n)
	}
}

// The stream says how many items wait as of the connect, and reconnects
// when that number changes, to say the new one. No sleeps: the server pings
// only after the test saved an item, and the test stops at the second
// connect.
func TestTheStreamReconnectsToSayANewOutboxCount(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	connected := make(chan struct{})
	saved := make(chan struct{})
	var mu sync.Mutex
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusServiceUnavailable) // nothing is ever sent
			return
		}
		mu.Lock()
		queries = append(queries, r.URL.RawQuery)
		n := len(queries)
		mu.Unlock()
		if n >= 2 {
			cancel() // the second connect is what this test waits for
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: hello\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		close(connected)
		select {
		case <-saved:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, ": ping\n\n") // the listener counts again on every ping
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "tok", Server: srv.URL})
	l := newListener(t, io.Discard)
	l.Wait = waits(1)
	go func() {
		select {
		case <-connected:
		case <-ctx.Done():
			return
		}
		if _, err := l.Store.Put("print", "k", "POST", "/v1/prints", map[string]any{}, srv.URL, "k", ""); err != nil {
			t.Error(err)
		}
		close(saved)
	}()
	l.Run(ctx)
	mu.Lock()
	defer mu.Unlock()
	if len(queries) != 2 || strings.Contains(queries[0], "outbox=") || !strings.HasSuffix(queries[1], "&outbox=1") {
		t.Errorf("queries %q", queries)
	}
}

func TestAnUnreadableTokenFileIsSaidOnceAndRetriedSlowly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes")
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("tok\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(tokenFile); err == nil {
		t.Skip("running as root: every file is readable")
	}
	useConfig(t, config.Config{TokenFile: tokenFile, Server: "https://api.layerdeck.example"})
	var stderr bytes.Buffer
	l := newListener(t, &stderr)
	var waited []time.Duration
	l.Wait = func(ctx context.Context, d time.Duration) bool {
		waited = append(waited, d)
		return len(waited) < 3
	}
	l.Run(context.Background())
	if n := strings.Count(stderr.String(), "cannot read the secret file "+tokenFile); n != 1 {
		t.Errorf("the unreadable token file was said %d times: %q", n, stderr.String())
	}
	for _, d := range waited {
		if d != maxBackoff {
			t.Errorf("waited %v between tries, want %v", waited, maxBackoff)
			break
		}
	}
}

func TestTheQueryCutsLongValuesTo64Characters(t *testing.T) {
	long := strings.Repeat("h", 100)
	q := Query("layerdeck", "2.0.0", long, "linux", "amd64", launch.Info{PID: 1}, 0)
	if !strings.Contains(q, "&host="+strings.Repeat("h", 64)+"&") {
		t.Errorf("query %s", q)
	}
}

func TestTheQueryCutsMultibyteValuesByCharacters(t *testing.T) {
	long := strings.Repeat("é", 100)
	q := Query("layerdeck", "2.0.0", long, "linux", "amd64", launch.Info{PID: 1}, 0)
	if want := "&host=" + strings.Repeat(url.QueryEscape("é"), 64) + "&"; !strings.Contains(q, want) {
		t.Errorf("query %s", q)
	}
}

// This binary answers "verify" with "not in this pre-release yet", so the
// notice must not tell anyone to run it.
func TestTheUpdateNoticeNamesNoCommandThisBinaryRefuses(t *testing.T) {
	if strings.Contains(checkAdvice, "verify") || checkAdvice != "compare its SHA-256 with SHA256SUMS on the release page" {
		t.Errorf("the notice is %q", checkAdvice)
	}
}

func TestSavedItemsAreSentWhileListening(t *testing.T) {
	var sent atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/prints" {
			sent.Add(1)
			w.WriteHeader(http.StatusCreated)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: hello\ndata: {}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "tok", Server: srv.URL})
	l := newListener(t, io.Discard)
	if _, err := l.Store.Put("print", "k", "POST", "/v1/prints", map[string]any{"source": "script"}, srv.URL, "k", ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil && l.Store.Count() > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()
	l.Run(ctx)
	if sent.Load() != 1 || l.Store.Count() != 0 {
		t.Errorf("sent %d, waiting %d", sent.Load(), l.Store.Count())
	}
}
