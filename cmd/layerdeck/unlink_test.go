package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/state"
)

// revoker is the server's DELETE /v1/bridge/token, answering status.
type revoker struct {
	srv  *httptest.Server
	mu   sync.Mutex
	seen []string
}

func newRevoker(t *testing.T, status int) *revoker {
	t.Helper()
	r := &revoker{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.seen = append(r.seen, req.Method+" "+req.URL.Path+" "+req.Header.Get("Authorization"))
		r.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *revoker) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.seen)
}

// linkedState is a linked config on server, a state folder of the test's
// own with saved items for two servers, one rejected, the history and the
// learned addresses.
func linkedState(t *testing.T, server string, cfg config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
	cfg.Server = server
	configSetup(t, cfg)
	store := outbox.New(state.OutboxDir(), nil)
	for _, s := range []string{server, "https://other.example"} {
		if _, err := store.Put("print", "k-"+filepath.Base(s), http.MethodPost, "/v1/prints", map[string]any{"a": 1}, s, "a print", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(state.OutboxDir(), "rejected"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state.OutboxDir(), "rejected", "r.json"),
		[]byte(`{"format":"layerdeck-outbox","server":"`+server+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(state.Dir(), history.FileName), addrbook.Path()} {
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func assertCleared(t *testing.T) {
	t.Helper()
	if n := outbox.New(state.OutboxDir(), nil).Count(); n != 0 {
		t.Errorf("%d saved items left", n)
	}
	for _, p := range []string{filepath.Join(state.OutboxDir(), "rejected", "r.json"), filepath.Join(state.Dir(), history.FileName), addrbook.Path()} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is left: %v", p, err)
		}
	}
	cfg, err := config.Load()
	if tok, _ := cfg.TokenValue(); err != nil || tok != "" {
		t.Errorf("the token is left: %v", err)
	}
}

func TestUnlinkRevokesTheTokenAndClearsTheStateFolder(t *testing.T) {
	r := newRevoker(t, http.StatusNoContent)
	linkedState(t, r.srv.URL, config.Config{Token: "tok-1", Printers: []config.Printer{{Serial: "01P00A1", IP: "192.168.1.5"}}})
	fake := controltest.Start(t)
	code, out, errOut := runOut(t, "unlink")
	if code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut)
	}
	if !slices.Equal(r.requests(), []string{"DELETE /v1/bridge/token Bearer tok-1"}) {
		t.Errorf("requests %q", r.requests())
	}
	assertCleared(t)
	if cfg, _ := config.Load(); len(cfg.Printers) != 1 || cfg.Printers[0].IP != "192.168.1.5" {
		t.Errorf("the printers' settings went: %+v", cfg.Printers)
	}
	if fake.Reloads() != 1 {
		t.Errorf("%d reloads", fake.Reloads())
	}
	for _, want := range []string{"revoked this computer's token on " + r.srv.URL, "cleared the state folder", "3 saved items", "link this computer again with: "} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q: %q", want, out)
		}
	}
	if strings.Contains(out+errOut, "tok-1") {
		t.Error("the token is shown")
	}
}

// A server out of reach: unlinked here anyway, and told plainly that the
// token stays valid there.
func TestUnlinkWithTheServerOutOfReachStillClearsHere(t *testing.T) {
	r := newRevoker(t, http.StatusNoContent)
	url := r.srv.URL
	r.srv.Close()
	linkedState(t, url, config.Config{Token: "tok-1", Site: "https://web.example"})
	code, _, errOut := runOut(t, "unlink")
	if code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut, "could not revoke this computer's token on "+url) ||
		!strings.Contains(errOut, "It stays valid there until you revoke it on the website: https://web.example/workshop/scripts") {
		t.Errorf("stderr %q", errOut)
	}
	assertCleared(t)
}

func TestUnlinkOfARevokedTokenIsDone(t *testing.T) {
	r := newRevoker(t, http.StatusUnauthorized)
	linkedState(t, r.srv.URL, config.Config{Token: "tok-1"})
	if code, _, errOut := runOut(t, "unlink"); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut)
	}
	assertCleared(t)
}

func TestUnlinkRemovesTheTokenFile(t *testing.T) {
	r := newRevoker(t, http.StatusNoContent)
	file := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(file, []byte("tok-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkedState(t, r.srv.URL, config.Config{TokenFile: file})
	code, out, errOut := runOut(t, "unlink")
	if code != 0 || !strings.Contains(out, "removed the token file "+file) {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
	if !slices.Equal(r.requests(), []string{"DELETE /v1/bridge/token Bearer tok-file"}) {
		t.Errorf("requests %q", r.requests())
	}
	assertCleared(t)
	if cfg, _ := config.Load(); cfg.TokenFile != file {
		t.Errorf("token_file %q: it names where the next link writes", cfg.TokenFile)
	}
}

func TestUnlinkWithNoTokenStillClears(t *testing.T) {
	r := newRevoker(t, http.StatusNoContent)
	linkedState(t, r.srv.URL, config.Config{})
	code, out, _ := runOut(t, "unlink")
	if code != 0 || !strings.Contains(out, "there is none to revoke") || len(r.requests()) != 0 {
		t.Errorf("exit %d, stdout %q, %d requests", code, out, len(r.requests()))
	}
	assertCleared(t)
}

// A job end the daemon records after an unlink or a server change, for
// the old account, is not added to the cleared history.
func TestAnOldAccountsJobEndIsNotRecorded(t *testing.T) {
	linkedState(t, "https://api.example", config.Config{Token: "tok-1"})
	if err := history.Clear(); err != nil {
		t.Fatal(err)
	}
	recordJob(history.Entry{From: history.FromPrinter, Title: "kept", Server: "https://API.example/"})
	recordJob(history.Entry{From: history.FromPrinter, Title: "other server", Server: "https://old.example"})
	recordJob(history.Entry{From: history.FromPrinter, Title: "no server"})
	if err := config.Update(func(c *config.Config) (bool, error) { c.Token = ""; return true, nil }); err != nil {
		t.Fatal(err)
	}
	recordJob(history.Entry{From: history.FromPrinter, Title: "after the unlink", Server: "https://api.example"})
	got, err := history.Read()
	if err != nil || len(got) != 1 || got[0].Title != "kept" {
		t.Errorf("history %+v, %v", got, err)
	}
}
