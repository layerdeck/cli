package outbox

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/hint"
)

func run(t *testing.T, s *Store, server, token string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Command(context.Background(), args, s, server, token, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestListFlushAndClear(t *testing.T) {
	captureLog(t)
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	offline := freeURL(t)
	s, _ := newStore(t)
	if _, err := s.Put("print", "k", "POST", "/v1/prints", map[string]any{}, offline, "Benchy Plate 1", ""); err != nil {
		t.Fatal(err)
	}
	s.Flush(context.Background(), FlushOptions{Server: offline, Token: "tok"}) // one attempt, its error noted
	code, out, _ := run(t, s, offline, "tok")
	if code != 0 || !strings.Contains(out, "1 waiting to send") ||
		!regexp.MustCompile(`print\s+\d+ s\s+1\s+Benchy Plate 1\s+could not reach the server`).MatchString(out) {
		t.Fatalf("list: %d %q", code, out)
	}

	// Linked to another server now: the old server's item is dropped, and a
	// new one goes to the new server.
	live := newServer(t, 0, answer{status: 400, body: `{"error":{"message":"nope"}}`})
	if code, out, _ := run(t, s, live.url, "tok", "clear", "--other-servers"); code != 0 || out != "deleted 1 item\n" {
		t.Fatalf("clear --other-servers: %d %q", code, out)
	}
	if _, err := s.Put("print", "k", "POST", "/v1/prints", map[string]any{}, live.url, "Benchy Plate 1", ""); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := run(t, s, live.url, "tok", "flush"); code != 0 || !strings.Contains(out, "sent 0, refused 1, waiting 0") {
		t.Fatalf("flush: %d %q", code, out)
	}
	_, out, _ = run(t, s, live.url, "tok")
	if !strings.Contains(out, "nothing waiting to send") || !strings.Contains(out, "1 refused by the server") ||
		!strings.Contains(out, "/home/me/layerdeck/layerdeck outbox clear --rejected") {
		t.Errorf("list after flush: %q", out)
	}
	if code, out, _ := run(t, s, live.url, "tok", "clear", "--rejected"); code != 0 || out != "deleted 1 item\n" || len(s.RejectedFiles()) != 0 {
		t.Errorf("clear: %d %q", code, out)
	}
}

func TestFlushSaysWhyItemsWaitAndExits1(t *testing.T) {
	offline := freeURL(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", offline, "")
	code, out, _ := run(t, s, offline, "tok", "flush")
	if code != 1 || !strings.Contains(out, "waiting 1 (could not reach the server") {
		t.Errorf("flush: %d %q", code, out)
	}
}

// A sent item whose file stays, or a refused one that cannot be moved, is
// still queued: flush says so and exits 1.
func TestFlushExits1WhileASettledItemIsStillQueued(t *testing.T) {
	captureLog(t)
	t.Run("a sent item that cannot be removed", func(t *testing.T) {
		srv := newServer(t, 0)
		s, _ := newStore(t)
		s.put(t, "print", "a", srv.url, "")
		old := removeFile
		removeFile = func(string) error { return errors.New("operation not permitted") }
		t.Cleanup(func() { removeFile = old })
		if code, out, _ := run(t, s, srv.url, "tok", "flush"); code != 1 || !strings.Contains(out, "sent 1, refused 0, waiting 1") {
			t.Errorf("flush: %d %q", code, out)
		}
	})
	t.Run("a refused item that cannot be moved", func(t *testing.T) {
		srv := newServer(t, 0, answer{status: 422, body: "{}"})
		s, _ := newStore(t)
		s.put(t, "print", "a", srv.url, "")
		if err := os.WriteFile(filepath.Join(s.Dir, "rejected"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if code, out, _ := run(t, s, srv.url, "tok", "flush"); code != 1 || !strings.Contains(out, "sent 0, refused 1, waiting 1") {
			t.Errorf("flush: %d %q", code, out)
		}
	})
}

// clear --other-servers deletes an item only after reading its server: one
// it cannot read may be this server's. Without a usable server of its own
// it deletes nothing.
func TestClearOtherServersDeletesOnlyItemsItCouldRead(t *testing.T) {
	captureLog(t)
	s, _ := newStore(t)
	mine := s.put(t, "print", "mine", "https://x.example", "")
	other := s.put(t, "print", "other", "https://other.example", "")
	unreadable := filepath.Join(s.Dir, "0000000000000000009-print-unreadable.json")
	if err := os.WriteFile(unreadable, []byte(`{"format":"layerdeck-outbox","server":`), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot := func() map[string]string {
		out := map[string]string{}
		for _, f := range []string{mine, other, unreadable} {
			raw, _ := os.ReadFile(f)
			out[f] = string(raw)
		}
		return out
	}
	before := snapshot()
	for _, server := range []string{"", "https://", "https://u:p@x.example"} {
		if code, _, errOut := run(t, s, server, "tok", "clear", "--other-servers"); code != 1 || !strings.Contains(errOut, "nothing was deleted") {
			t.Errorf("server %q: exit %d, stderr %q", server, code, errOut)
		}
	}
	if after := snapshot(); !reflect.DeepEqual(before, after) {
		t.Fatalf("the queue changed without a usable server")
	}
	if code, out, _ := run(t, s, "HTTPS://X.example:443/", "tok", "clear", "--other-servers"); code != 0 || out != "deleted 1 item\n" {
		t.Fatalf("clear --other-servers: %d %q", code, out)
	}
	for f, want := range map[string]bool{mine: true, other: false, unreadable: true} {
		if _, err := os.Stat(f); (err == nil) != want {
			t.Errorf("%s: kept %v, want %v", filepath.Base(f), err == nil, want)
		}
	}
}

// clear says what it could not delete: it names the file, the cause and the
// fix, counts only real deletions, and exits 1. A file already gone counts as
// deleted.
func TestClearSaysWhatItCouldNotDelete(t *testing.T) {
	captureLog(t)
	s, _ := newStore(t)
	a := s.put(t, "print", "a", "https://other.example", "")
	b := s.put(t, "print", "b", "https://other.example", "")
	c := s.put(t, "print", "c", "https://other.example", "")
	old := removeFile
	removeFile = func(path string) error {
		switch path {
		case b:
			return errors.New("operation not permitted")
		case c:
			return fs.ErrNotExist
		}
		return old(path)
	}
	t.Cleanup(func() { removeFile = old })
	code, out, errOut := run(t, s, "https://x.example", "tok", "clear", "--other-servers")
	if code != 1 || out != "deleted 2 of 3 items\n" {
		t.Errorf("clear: %d %q", code, out)
	}
	if !strings.Contains(errOut, b) || !strings.Contains(errOut, "operation not permitted") ||
		!strings.Contains(errOut, "make "+filepath.Dir(b)+" writable") || strings.Contains(errOut, a) || strings.Contains(errOut, c) {
		t.Errorf("stderr %q", errOut)
	}
	if _, err := os.Stat(a); err == nil {
		t.Error("the item that could be deleted is still there")
	}
	if _, err := os.Stat(b); err != nil {
		t.Error("the item that could not be deleted is gone")
	}
}

// A server address in an item may carry a password (an edited file; the
// import moves such a Python item to rejected/): the listing never shows
// it.
func TestTheListNeverShowsAServersPassword(t *testing.T) {
	s, _ := newStore(t)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"format":"layerdeck-outbox","kind":"print","key":"k","label":"Benchy","method":"POST","path":"/v1/prints",` +
		`"server":"https://u:SENTINEL@x.example/?k=SENTINEL","created_at":"2026-12-01T00:00:00Z","attempts":0,"last_error":"","body":{}}`
	if err := os.WriteFile(filepath.Join(s.Dir, "0000000000000000001-print-k.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := run(t, s, "https://x.example", "tok")
	if code != 0 || strings.Contains(out+errOut, "SENTINEL") || !strings.Contains(out, "(for https://x.example/)") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
	}
}

func TestClearNeedsWhatToClear(t *testing.T) {
	s, _ := newStore(t)
	if code, _, errOut := run(t, s, "https://x.example", "", "clear"); code != 2 || !strings.Contains(errOut, "usage: layerdeck outbox") {
		t.Errorf("clear alone: %d %q", code, errOut)
	}
	if code, out, _ := run(t, s, "https://x.example", "", "--help"); code != 0 || !strings.Contains(out, "usage: layerdeck outbox") {
		t.Errorf("help: %d %q", code, out)
	}
}
