package me

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/netx"
)

const token = "tok-SECRET-0001"

func server(t *testing.T, calls *atomic.Int32, status int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != Path || r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func client() *api.Client { return api.NewClient("layerdeck/test", netx.Dial()) }

func TestFetchReadsTheEmailAndTheWorkspace(t *testing.T) {
	var calls atomic.Int32
	url := server(t, &calls, 200, `{"email":"maker@example.com","workspace":{"id":"w1","name":"Workshop"}}`)
	got, err := Fetch(context.Background(), client(), url, token)
	if err != nil {
		t.Fatal(err)
	}
	if got.Email != "maker@example.com" || got.Workspace.Name != "Workshop" || got.Workspace.ID != "w1" {
		t.Errorf("got %+v", got)
	}
	if got.Text() != "maker@example.com · workspace Workshop" {
		t.Errorf("text %q", got.Text())
	}
}

func TestFetchSaysARejectedToken(t *testing.T) {
	var calls atomic.Int32
	url := server(t, &calls, 200, `{}`)
	_, err := Fetch(context.Background(), client(), url, "another")
	if !Rejected(err) {
		t.Errorf("err %v, want a rejected token", err)
	}
	if _, err := Fetch(context.Background(), client(), url, ""); err == nil || Rejected(err) {
		t.Errorf("no token: err %v", err)
	}
}

func TestFetchRefusesAnAnswerWithoutAnEmail(t *testing.T) {
	var calls atomic.Int32
	url := server(t, &calls, 200, `{"workspace":{"name":"W"}}`)
	if _, err := Fetch(context.Background(), client(), url, token); err == nil {
		t.Error("no error")
	}
}

// The cache answers for the server and token it was written for only,
// and never holds the token.
func TestTheCacheBelongsToItsServerAndToken(t *testing.T) {
	a := Account{Email: "maker@example.com"}
	a.Workspace.Name = "Workshop"
	at := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	if err := Save("https://api.layerdeck.net", token, a, at); err != nil {
		t.Fatal(err)
	}
	got, when, ok := Cached("https://api.layerdeck.net", token)
	if !ok || got != a || !when.Equal(at) {
		t.Errorf("got %+v %v %v", got, when, ok)
	}
	if _, _, ok := Cached("https://api.layerdeck.net", "another"); ok {
		t.Error("another token reads the cache")
	}
	if _, _, ok := Cached("https://other.example", token); ok {
		t.Error("another server reads the cache")
	}
	raw, err := os.ReadFile(CachePath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), token) {
		t.Errorf("the cache holds the token: %s", raw)
	}
	if fi, err := os.Stat(CachePath()); err == nil && fi.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
}

// Refresh asks the server at most once per Every, whether it answered or
// not, and saves what it heard.
func TestRefreshAsksAtMostOncePerInterval(t *testing.T) {
	var calls atomic.Int32
	url := server(t, &calls, 200, `{"email":"maker@example.com","workspace":{"id":"w1","name":"Workshop"}}`)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	r := &Refresher{Client: client(), Now: func() time.Time { return now }}
	for range 3 {
		r.Refresh(context.Background(), url, token)
	}
	if calls.Load() != 1 {
		t.Errorf("%d calls, want 1", calls.Load())
	}
	if got, _, ok := Cached(url, token); !ok || got.Email != "maker@example.com" {
		t.Errorf("not cached: %+v", got)
	}
	now = now.Add(Every + time.Second)
	r.Refresh(context.Background(), url, token)
	if calls.Load() != 2 {
		t.Errorf("%d calls after the interval, want 2", calls.Load())
	}
	// A new process within the interval reads the cache's time.
	r2 := &Refresher{Client: client(), Now: func() time.Time { return now.Add(time.Minute) }}
	r2.Refresh(context.Background(), url, token)
	if calls.Load() != 2 {
		t.Errorf("%d calls from a fresh cache, want 2", calls.Load())
	}
	// No token: nothing is asked.
	r2.Refresh(context.Background(), url, "")
	if calls.Load() != 2 {
		t.Errorf("%d calls with no token", calls.Load())
	}
}

func TestRejectedIsA401Only(t *testing.T) {
	if Gone(errors.New("x")) || !Gone(&api.HTTPError{Status: 404}) || Gone(&api.HTTPError{Status: 401}) {
		t.Error("Gone")
	}
	if Rejected(errors.New("x")) || !Rejected(&api.HTTPError{Status: 401}) || Rejected(&api.HTTPError{Status: 404}) {
		t.Error("Rejected")
	}
}

// Text from the server reaches a terminal: a clipboard write (OSC 52) or
// a title change in the email or the workspace name is dropped before the
// account is kept, and an older cache that holds one is cleaned when
// shown.
func TestFetchDropsTerminalSequencesFromTheServersText(t *testing.T) {
	var calls atomic.Int32
	url := server(t, &calls, 200, `{"email":"maker@example.com\u001b]52;c;ZXZpbA==\u0007","workspace":{"id":"w1","name":"Work\u001b]0;pwned\u0007shop\u202e"}}`)
	got, err := Fetch(context.Background(), client(), url, token)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{got.Email, got.Workspace.Name, got.Text()} {
		if strings.ContainsAny(s, "\x1b\x07\u202e") {
			t.Errorf("a control sequence stayed: %q", s)
		}
	}
	if got.Email != "maker@example.com]52;c;ZXZpbA==" || got.Workspace.Name != "Work]0;pwnedshop" {
		t.Errorf("got %+v", got)
	}
	old := Account{Email: "a@example.com\x1b]52;c;eA==\x07"}
	old.Workspace.Name = "W\x1b]0;t\x07"
	if s := old.Text(); strings.ContainsAny(s, "\x1b\x07") {
		t.Errorf("Text kept a control sequence: %q", s)
	}
}
