package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/telemetry"
	"github.com/layerdeck/cli/internal/version"
)

// bridge is the Layerdeck server as far as a remote update uses it: the
// event stream, whose first connection says hello and then the update
// event, and the health reports it keeps.
type bridge struct {
	srv     *httptest.Server
	mu      sync.Mutex
	streams int
	reports []telemetry.Health
	raw     [][]byte
}

const remoteRequestID = "0c6f2a8e-5d1b-4b8e-9c2a-6f7e8d9a0b1c"

func newBridge(t *testing.T, token string) *bridge {
	t.Helper()
	b := &bridge{}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/bridge/events":
			b.mu.Lock()
			b.streams++
			first := b.streams == 1
			b.mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
			if first {
				// The website's Update: a request id, nothing else is used.
				_, _ = io.WriteString(w, "event: update\ndata: {\"request_id\":\""+remoteRequestID+"\",\"version\":\"9.9.9\"}\n\n")
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case telemetry.HealthPath:
			raw, _ := io.ReadAll(r.Body)
			var h telemetry.Health
			_ = json.Unmarshal(raw, &h)
			b.mu.Lock()
			b.reports = append(b.reports, h)
			b.raw = append(b.raw, raw)
			b.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/v1/bridge/printers":
			_, _ = io.WriteString(w, "[]")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(b.srv.Close)
	return b
}

// states is the update states reported so far, each once in a row.
func (b *bridge) states() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, h := range b.reports {
		if h.Update == nil {
			continue
		}
		s := h.Update.State + " " + h.Update.RequestID
		if len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen within 10 s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The website's Update end to end: the stream sends update, the daemon
// reports checking, downloading, installing and restarting, installs the
// channel's signed release from the release site, restarts, and the
// daemon started again with the new binary reports done under the same
// request id.
func TestTheWebsitesUpdateInstallsAndTheRestartedDaemonSaysDone(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.6", true)
	b := newBridge(t, "tok")
	exe, _ := updateSetup(t, r, "2.0.0-alpha.5", config.Config{Server: b.srv.URL, Token: "tok"})
	var execd []string
	old := execSelf
	execSelf = func(path string, argv, _ []string) error {
		execd = append([]string{path}, argv...)
		return errors.New("exec refused in a test")
	}
	t.Cleanup(func() { execSelf = old })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stderr := &lockedBuffer{}
	code := make(chan int, 1)
	go func() { code <- runDaemon(ctx, nil, stderr) }()
	select {
	case c := <-code:
		want := 1 // execSelf refused
		if runtime.GOOS == "windows" {
			want = launch.RestartExitCode
		}
		if c != want || (runtime.GOOS != "windows" && (len(execd) == 0 || execd[0] != exe)) {
			t.Fatalf("exit %d, exec %q, stderr %q", c, execd, stderr.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("the daemon did not restart; stderr %q", stderr.String())
	}
	if got := fileText(t, exe); got != string(releaseBinary("2.0.0-alpha.6", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", got)
	}
	want := []string{"checking " + remoteRequestID, "downloading " + remoteRequestID, "installing " + remoteRequestID, "restarting " + remoteRequestID}
	if got := b.states(); !slices.Equal(got, want) {
		t.Errorf("states %q, want %q", got, want)
	}

	// The new binary starts: this test runs as it.
	version.Version = "2.0.0-alpha.6"
	ctx2, cancel2 := context.WithCancel(context.Background())
	code2 := make(chan int, 1)
	go func() { code2 <- runDaemon(ctx2, nil, stderr) }()
	defer func() {
		cancel2()
		<-code2
	}()
	waitFor(t, "the done report", func() bool {
		s := b.states()
		return len(s) > 0 && s[len(s)-1] == "done "+remoteRequestID
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	last := b.reports[len(b.reports)-1]
	if u := last.Update; u.From != "2.0.0-alpha.5" || u.To != "2.0.0-alpha.6" || last.Version != "2.0.0-alpha.6" {
		t.Errorf("done report %+v, version %s", u, last.Version)
	}
	if s := last.Settings; s == nil || !s.RemoteUpdate || s.Service != telemetry.ServiceNone {
		t.Errorf("settings %+v", s)
	}
	for _, raw := range b.raw {
		if bad := telemetry.FreeText(raw); len(bad) > 0 {
			t.Errorf("free text %v in %s", bad, raw)
		}
		if strings.Contains(string(raw), "9.9.9") {
			t.Errorf("the event's version reached a report: %s", raw)
		}
	}
}
