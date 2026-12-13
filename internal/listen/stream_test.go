package listen

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
)

func TestStreamSaysTheTokenWasRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "revoked", Server: srv.URL})
	var states []string
	l := newListener(t, io.Discard)
	l.Wait = waits(0)
	l.OnState = func(state, detail string) {
		states = append(states, state)
		if state == StateTokenRejected && !strings.Contains(detail, "link") {
			t.Errorf("detail %q does not say how to relink", detail)
		}
	}
	l.Stream(context.Background(), nil)
	if got := strings.Join(states, ","); got != "connecting,token_rejected" {
		t.Errorf("states %s", got)
	}
}

func TestStreamSaysWhenNotLinked(t *testing.T) {
	useConfig(t, config.Config{})
	var states []string
	l := newListener(t, io.Discard)
	l.Wait = waits(0)
	l.OnState = func(state, _ string) { states = append(states, state) }
	l.Stream(context.Background(), nil)
	if got := strings.Join(states, ","); got != "connecting,not_linked" {
		t.Errorf("states %s", got)
	}
}

// A hello says the stream is up, and wakes the outbox: what was saved
// while it was down goes out.
func TestStreamWakesTheOutboxOnHello(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	useConfig(t, config.Config{Token: "tok", Server: srv.URL})
	var mu sync.Mutex
	var states []string
	l := newListener(t, io.Discard)
	l.OnState = func(state, _ string) {
		mu.Lock()
		states = append(states, state)
		mu.Unlock()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	wake := make(chan struct{}, 1)
	woke := make(chan struct{})
	go func() {
		<-wake
		close(woke)
		cancel()
	}()
	l.Stream(ctx, wake)
	select {
	case <-woke:
	default:
		t.Fatal("the hello did not wake the outbox")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(states) < 2 || states[0] != StateConnecting || states[1] != StateConnected {
		t.Errorf("states %v", states)
	}
}
