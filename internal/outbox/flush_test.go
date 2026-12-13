package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

func TestSentInCreationOrderWithTheTokenAndRemoved(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	for _, k := range []string{"a", "b", "c"} {
		s.put(t, "print", k, srv.url, "")
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(r.Sent) != 3 || r.Waiting != 0 || !reflect.DeepEqual(srv.keys(), []string{"a", "b", "c"}) {
		t.Fatalf("result %+v, sent %v", r, srv.keys())
	}
	if srv.reqs()[0].Auth != "Bearer tok" || len(s.Files()) != 0 {
		t.Errorf("auth %q, left %v", srv.reqs()[0].Auth, s.Files())
	}
}

func TestTheSavedBodyGoesOutByteForByte(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	body := json.RawMessage(`{"key":"a","filament_used_g":0.0,"big":1e+16}`)
	if _, err := s.Put("print", "a", "POST", "/v1/prints", body, srv.url, "a", ""); err != nil {
		t.Fatal(err)
	}
	s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if got := srv.reqs(); len(got) != 1 || string(got[0].Raw) != string(body) {
		t.Errorf("sent %q", got)
	}
}

func TestAWaitingEventHoldsTheRestOfItsJobOnly(t *testing.T) {
	srv := newServer(t, 0, answer{status: 503, body: "{}"}, answer{status: 201, body: "{}"}, answer{status: 201, body: "{}"})
	s, _ := newStore(t)
	s.put(t, "event", "p/1/started", srv.url, "p/1")
	s.put(t, "event", "p/2/started", srv.url, "p/2")
	s.put(t, "event", "p/1/completed", srv.url, "p/1")
	s.put(t, "preview", "p/2", srv.url, "p/2")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if !reflect.DeepEqual(srv.keys(), []string{"p/1/started", "p/2/started", "p/2"}) {
		t.Errorf("sent %v", srv.keys())
	}
	if got := s.itemKeys(t, s.Files()); !reflect.DeepEqual(got, []string{"p/1/started", "p/1/completed"}) || r.Waiting != 2 {
		t.Errorf("left %v, waiting %d", got, r.Waiting)
	}
}

func TestTwoServerErrorsInARowStopTheFlush(t *testing.T) {
	srv := newServer(t, 0, answer{status: 500, body: "{}"}, answer{status: 502, body: "{}"})
	s, _ := newStore(t)
	for _, k := range []string{"a", "b", "c", "d"} {
		s.put(t, "print", k, srv.url, "")
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(srv.reqs()) != 2 || !strings.Contains(r.Stopped, "502") || r.Waiting != 4 {
		t.Errorf("result %+v after %d requests", r, len(srv.reqs()))
	}
	item, _ := ReadItem(s.Files()[0])
	if item.Attempts != 1 || item.LastError != "the server answered 500" || item.LastAttemptAt == "" {
		t.Errorf("first item %+v", item)
	}
}

func TestAPreviewWithoutItsPrintYetIsRetriedThenRejected(t *testing.T) {
	// The first flush: the preview gets 404, the print after it 201. Every
	// later flush: the preview alone, 404 again.
	answers := []answer{{status: 404, body: "{}"}, {status: 201, body: "{}"}}
	for i := 1; i < PreviewTries; i++ {
		answers = append(answers, answer{status: 404, body: "{}"})
	}
	srv := newServer(t, 0, answers...)
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "preview", "p1", srv.url, "")
	s.put(t, "print", "print", srv.url, "")
	for i := 0; i < PreviewTries; i++ {
		s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	}
	if len(s.Files()) != 0 || len(s.RejectedFiles()) != 1 || !strings.Contains(log.String(), "still has no print") {
		t.Errorf("files %v, rejected %v, log %q", s.Files(), s.RejectedFiles(), log.String())
	}
}

func TestARefusedItemGoesToRejectedWithTheAnswer(t *testing.T) {
	srv := newServer(t, 0, answer{status: 422, body: `{"error":{"message":"bad consumptions"}}`})
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(r.Rejected) != 1 || len(s.Files()) != 0 || len(s.RejectedFiles()) != 1 {
		t.Fatalf("result %+v", r)
	}
	item, _ := ReadItem(s.RejectedFiles()[0])
	errObj, _ := item.Rejected.Response["error"].(map[string]any)
	if item.Rejected.Status != 422 || errObj["message"] != "bad consumptions" || item.Rejected.At == "" {
		t.Errorf("rejected %+v", item.Rejected)
	}
	if !strings.Contains(log.String(), "the server refused saved print a (422") {
		t.Errorf("log %q", log.String())
	}
}

// What the server answers can echo anything: only the safe fields reach
// rejected/ or the log, the token in them is REDACTED, and each is short.
func TestARefusalKeepsOnlySafeFieldsAndABoundedAnswer(t *testing.T) {
	const token = "mat_SENTINEL_token_value"
	long := strings.Repeat("x", 10_000)
	srv := newServer(t, 0, answer{status: 422, body: `{"error":{"code":"INVALID","message":"bad ` + token + `",` +
		`"debug":{"cookie":"LEAKED_VALUE"}},"access_token":"LEAKED_VALUE","echo":"Bearer ` + token + `",` +
		`"session":"LEAKED_VALUE","items":["LEAKED_VALUE"],"detail":"` + long + `"}`})
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: token})
	if len(s.RejectedFiles()) != 1 {
		t.Fatalf("rejected %v", s.RejectedFiles())
	}
	raw, _ := os.ReadFile(s.RejectedFiles()[0])
	for where, text := range map[string]string{"rejected/": string(raw), "the log": log.String()} {
		if strings.Contains(text, token) || strings.Contains(text, "LEAKED_VALUE") {
			t.Errorf("%s holds a secret: %.400s", where, text)
		}
	}
	if len(raw) > 2000 {
		t.Errorf("rejected item is %d bytes", len(raw))
	}
	item, _ := ReadItem(s.RejectedFiles()[0])
	want := map[string]any{"error": map[string]any{"code": "INVALID", "message": "bad REDACTED"},
		"detail": strings.Repeat("x", maxField) + "…"}
	if !reflect.DeepEqual(item.Rejected.Response, want) {
		t.Errorf("answer kept as %v", item.Rejected.Response)
	}
}

// writeItem saves an item file as an import or an edit could leave it,
// without Put's checks.
func writeItem(t *testing.T, s *Store, name string, item Item) string {
	t.Helper()
	item.Format = Format
	data, err := encode(item)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A saved item names its server and its path. Joined as text, a path
// such as "@host/x" would make the server's address a user name and send
// the bearer to host: the item goes to rejected/ and nothing is dialled.
func TestAReplayedItemCannotChangeTheDestination(t *testing.T) {
	log := captureSaid(t)
	srv, other := newServer(t, 0), newServer(t, 0)
	otherHost := strings.TrimPrefix(other.url, "http://")
	s, dials := newStore(t)
	for i, path := range []string{"@" + otherHost + "/v1/prints", "//" + otherHost + "/v1/prints", "/v1/prints?to=" + otherHost} {
		writeItem(t, s, fmt.Sprintf("%019d-print-%016d.json", i+1, i), Item{Kind: "print", Key: path, Method: "POST",
			Path: path, Server: srv.url, CreatedAt: nowUTC(), Body: json.RawMessage(`{}`)})
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(srv.reqs())+len(other.reqs()) != 0 || dials.Load() != 0 {
		t.Fatalf("requests %v and %v, %d dials", srv.reqs(), other.reqs(), dials.Load())
	}
	if len(r.Rejected) != 3 || len(s.Files()) != 0 || len(s.RejectedFiles()) != 3 {
		t.Errorf("result %+v, rejected %v", r, s.RejectedFiles())
	}
	if !strings.Contains(log.String(), "outbox clear --rejected") {
		t.Errorf("log %q", log.String())
	}
}

// An item's server is compared by its canonical form, and one with a user
// name or password matches no server and is never sent or shown with it.
func TestAnItemGoesOnlyToItsOwnCanonicalServer(t *testing.T) {
	log := captureSaid(t)
	srv := newServer(t, 0)
	s, _ := newStore(t)
	writeItem(t, s, "0000000000000000001-print-a.json", Item{Kind: "print", Key: "a", Method: "POST", Path: "/v1/prints",
		Server: strings.ToUpper(srv.url) + "/", CreatedAt: nowUTC(), Body: json.RawMessage(`{"key":"a"}`)})
	writeItem(t, s, "0000000000000000002-print-b.json", Item{Kind: "print", Key: "b", Method: "POST", Path: "/v1/prints",
		Server: strings.Replace(srv.url, "http://", "http://u:SENTINEL@", 1), CreatedAt: nowUTC(), Body: json.RawMessage(`{"key":"b"}`)})
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if !reflect.DeepEqual(srv.keys(), []string{"a"}) || r.OtherServer != 1 {
		t.Errorf("sent %v, result %+v", srv.keys(), r)
	}
	if strings.Contains(log.String(), "SENTINEL") {
		t.Errorf("the log shows the password: %q", log.String())
	}
}

func TestARevokedTokenKeepsEverythingUntilRelinked(t *testing.T) {
	srv := newServer(t, 0, answer{status: 401, body: `{"error":{"code":"UNAUTHORIZED"}}`})
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	s.put(t, "print", "b", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "revoked"})
	if r.Waiting != 2 || !strings.HasPrefix(r.Stopped, "the token was refused (401)") || len(srv.reqs()) != 1 {
		t.Fatalf("result %+v", r)
	}
	if !strings.Contains(log.String(), "rejected this computer's token") || !strings.Contains(log.String(), "saved items wait until then") {
		t.Errorf("log %q", log.String())
	}
	r = s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "relinked"})
	if len(r.Sent) != 2 || srv.reqs()[1].Auth != "Bearer relinked" {
		t.Errorf("after relink %+v", r)
	}
}

func TestATooManyRequestsStopsWithItsRetryAfter(t *testing.T) {
	srv := newServer(t, 0, answer{status: 429, body: "{}", header: map[string]string{"Retry-After": "120"}})
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if r.RetryAfter != 120*time.Second || r.Stopped != "the server asked to wait (429)" {
		t.Errorf("result %+v", r)
	}
}

func TestOfflineTheFlushTriesOnceAndStops(t *testing.T) {
	url := freeURL(t)
	s, dials := newStore(t)
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		s.put(t, "print", k, url, "")
	}
	r := s.Flush(context.Background(), FlushOptions{Server: url, Token: "tok"})
	if dials.Load() != 1 || r.Waiting != 5 || !strings.HasPrefix(r.Stopped, "could not reach the server") {
		t.Errorf("%d dials, result %+v", dials.Load(), r)
	}
	item, _ := ReadItem(s.Files()[0])
	if !strings.Contains(item.LastError, "could not reach the server") {
		t.Errorf("last_error %q", item.LastError)
	}
}

func TestNotLinkedSendsNothing(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url})
	if r.Stopped != "this computer is not linked" || r.Waiting != 1 || len(srv.reqs()) != 0 {
		t.Errorf("result %+v", r)
	}
}

func TestTheDeadlineLeavesTheRestButStillTriesMust(t *testing.T) {
	defer func(old time.Duration) { mustShare = old }(mustShare)
	mustShare = 300 * time.Millisecond
	srv := newServer(t, 100*time.Millisecond)
	s, _ := newStore(t)
	for i := 0; i < 10; i++ {
		s.put(t, "print", "old"+strconv.Itoa(i), srv.url, "")
	}
	must := filepath.Base(s.put(t, "print", "mine", srv.url, ""))
	started := time.Now()
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok", Deadline: time.Now().Add(time.Second), Must: must})
	if took := time.Since(started); took > 1500*time.Millisecond {
		t.Errorf("took %v with a 1 s budget", took)
	}
	keys := srv.keys()
	if len(keys) < 2 || keys[len(keys)-1] != "mine" || r.Outcome(must) != "sent" || len(r.Sent) > 10 {
		t.Errorf("sent %v, outcome %s", keys, r.Outcome(must))
	}
	if r.Stopped != "" || s.Count() != 11-len(r.Sent) {
		t.Errorf("stopped %q, %d left after %d sent", r.Stopped, s.Count(), len(r.Sent))
	}
}

// The hook's budget is wall-clock: a lock another process holds does not
// add its own wait on top.
func TestAHeldLockEndsTheWaitAtTheDeadline(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	held, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	started := time.Now()
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok", Wait: 30 * time.Second, Deadline: time.Now().Add(300 * time.Millisecond)})
	if took := time.Since(started); !r.Locked || took > 2*time.Second {
		t.Errorf("locked %v after %v; the deadline was 300 ms away", r.Locked, took)
	}
}

// ...and a server that takes the current print and never answers gets only
// what is left of the budget, not another 15 s.
func TestAStalledCurrentPrintEndsAtTheDeadline(t *testing.T) {
	srv := newServer(t, 0)
	srv.stall()
	s, _ := newStore(t)
	must := filepath.Base(s.put(t, "print", "mine", srv.url, ""))
	started := time.Now()
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok", Deadline: time.Now().Add(400 * time.Millisecond), Must: must})
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("took %v with 400 ms left", took)
	}
	if r.Outcome(must) != "waiting" || s.Count() != 1 {
		t.Errorf("outcome %s, %d left", r.Outcome(must), s.Count())
	}
}

func TestABusyOutboxIsLeftToTheOtherFlusher(t *testing.T) {
	srv := newServer(t, 0)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	held, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if !r.Locked || r.Waiting != 1 || len(srv.reqs()) != 0 {
		t.Errorf("result %+v", r)
	}
}

func TestTwoFlushersSendEachItemOnce(t *testing.T) {
	srv := newServer(t, 20*time.Millisecond)
	s, _ := newStore(t)
	var want []string
	for i := 0; i < 12; i++ {
		k := "k" + string(rune('a'+i))
		want = append(want, k)
		s.put(t, "print", k, srv.url, "")
	}
	other := New(s.Dir, s.Client) // a second process's view of the same folder
	var wg sync.WaitGroup
	for _, st := range []*Store{s, other} {
		wg.Add(1)
		go func(st *Store) {
			defer wg.Done()
			st.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok", Wait: 30 * time.Second})
		}(st)
	}
	wg.Wait()
	if got := srv.keys(); !reflect.DeepEqual(got, want) || len(s.Files()) != 0 {
		t.Errorf("sent %v", got)
	}
}

// TestHelperPutAgain is not a test: TestAReplacementDuringASendIsKeptAndSentNext
// runs it as a second process that saves a newer copy of item "a".
func TestHelperPutAgain(t *testing.T) {
	dir := os.Getenv("LD_OUTBOX_DIR")
	if dir == "" {
		t.Skip("helper process only")
	}
	s := New(dir, nil)
	if _, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{"key": "a", "version": 2}, os.Getenv("LD_OUTBOX_SERVER"), "a", ""); err != nil {
		t.Fatal(err)
	}
}

// A reslice saved by another process while the first copy's POST is in
// flight must not be removed when that POST succeeds.
func TestAReplacementDuringASendIsKeptAndSentNext(t *testing.T) {
	srv := newServer(t, 0)
	release := srv.hold()
	defer release()
	s, _ := newStore(t)
	if _, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{"key": "a", "version": 1}, srv.url, "a", ""); err != nil {
		t.Fatal(err)
	}
	done := make(chan FlushResult, 1)
	go func() { done <- s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"}) }()
	<-srv.started // the first POST is in flight, and held
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperPutAgain$")
	cmd.Env = append(os.Environ(), "LD_OUTBOX_DIR="+s.Dir, "LD_OUTBOX_SERVER="+srv.url)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the second process: %v\n%s", err, out)
	}
	release()
	r := <-done
	if len(r.Sent) != 1 || r.Waiting != 1 || s.Count() != 1 {
		t.Fatalf("after the held send: %+v, %d left", r, s.Count())
	}
	r = s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	var versions []any
	for _, q := range srv.reqs() {
		versions = append(versions, q.Body["version"])
	}
	if len(r.Sent) != 1 || s.Count() != 0 || !reflect.DeepEqual(versions, []any{1.0, 2.0}) {
		t.Errorf("sent versions %v, %d left", versions, s.Count())
	}
}

func TestOldItemsAreSentWithAWarning(t *testing.T) {
	srv := newServer(t, 0)
	log := captureSaid(t)
	s, _ := newStore(t)
	file := s.put(t, "print", "a", srv.url, "")
	item, _ := ReadItem(file)
	item.CreatedAt = "2026-09-01T10:00:00Z"
	raw, _ := json.Marshal(item)
	_ = os.WriteFile(file, raw, 0o600)
	s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(srv.reqs()) != 1 || !strings.Contains(log.String(), "older than 30 days") {
		t.Errorf("log %q", log.String())
	}
}

func TestRejectedItemsAreCapped(t *testing.T) {
	answers := make([]answer, 5)
	for i := range answers {
		answers[i] = answer{status: 400, body: "{}"}
	}
	srv := newServer(t, 0, answers...)
	captureSaid(t)
	s, _ := newStore(t)
	s.MaxRejected = 3
	for _, k := range []string{"a", "b", "c", "d", "e"} {
		s.put(t, "print", k, srv.url, "")
	}
	s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if got := s.itemKeys(t, s.RejectedFiles()); !reflect.DeepEqual(got, []string{"c", "d", "e"}) {
		t.Errorf("rejected %v", got)
	}
}

func TestItemsForAnotherServerStayAndAreNotSentThere(t *testing.T) {
	srv := newServer(t, 0)
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "old", "https://old.example", "")
	s.put(t, "print", "new", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if !reflect.DeepEqual(srv.keys(), []string{"new"}) || r.OtherServer != 1 || !reflect.DeepEqual(s.itemKeys(t, s.Files()), []string{"old"}) {
		t.Errorf("sent %v, result %+v", srv.keys(), r)
	}
	if !strings.Contains(log.String(), "https://old.example") || !strings.Contains(log.String(), "outbox clear --other-servers") {
		t.Errorf("log %q", log.String())
	}
}

func TestNoItemEverHoldsTheToken(t *testing.T) {
	url := freeURL(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", url, "")
	s.Flush(context.Background(), FlushOptions{Server: url, Token: "mat_secret_token_value"})
	for _, f := range append(s.Files(), s.RejectedFiles()...) {
		if raw, _ := os.ReadFile(f); strings.Contains(string(raw), "mat_secret_token_value") {
			t.Errorf("%s holds the token", f)
		}
	}
}

// One plate sliced for two servers waits as two items, and each goes only
// to its own server.
func TestOnePlateForTwoServersGoesToEachServerOnce(t *testing.T) {
	a, b := newServer(t, 0), newServer(t, 0)
	s, _ := newStore(t)
	for _, srv := range []*fakeServer{a, b} {
		if _, err := s.Put("print", "same", "POST", "/v1/prints", map[string]any{"key": "same", "to": srv.url}, srv.url, "same", ""); err != nil {
			t.Fatal(err)
		}
	}
	for i, srv := range []*fakeServer{a, b} {
		r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
		if got := srv.reqs(); len(got) != 1 || got[0].Body["to"] != srv.url || len(r.Sent) != 1 || s.Count() != 1-i {
			t.Errorf("flush %d: sent %v, result %+v, %d left", i, got, r, s.Count())
		}
	}
}

// injectUnsyncedWrite makes the next item write behave as a failed folder
// sync: the file is renamed into place, then, while it is visible, during
// lasts, and the write reports fsx.ErrNotDurable. Later writes are real.
func injectUnsyncedWrite(t *testing.T, during func()) {
	t.Helper()
	old := writeFile
	t.Cleanup(func() { writeFile = old })
	var once sync.Once
	writeFile = func(path string, data []byte) error {
		injected := false
		once.Do(func() { injected = true })
		if err := fsx.WriteAtomic(path, data); err != nil || !injected {
			return err
		}
		during()
		return fmt.Errorf("%w (%s: input/output error)", fsx.ErrNotDurable, filepath.Dir(path))
	}
}

// A print whose folder sync fails is visible for a moment after the rename.
// Put takes it back before it lets go of the write lock, and a flusher of
// another process reads only under that lock, so it never sends the
// unsynced copy: a new item is not sent at all, a replaced one goes as it
// was before.
func TestAnItemWhoseFolderSyncFailedIsNeverSent(t *testing.T) {
	for _, replacing := range []bool{false, true} {
		t.Run(map[bool]string{false: "a new item", true: "a replacement"}[replacing], func(t *testing.T) {
			srv := newServer(t, 0)
			s, _ := newStore(t)
			if replacing {
				if _, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{"key": "a", "version": 1}, srv.url, "a", ""); err != nil {
					t.Fatal(err)
				}
			}
			flushed := make(chan FlushResult, 1)
			injectUnsyncedWrite(t, func() {
				other := New(s.Dir, s.Client) // an independent flusher
				go func() {
					flushed <- other.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok", Wait: 5 * time.Second})
				}()
				time.Sleep(300 * time.Millisecond) // it lists the file and waits to read it
			})
			_, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{"key": "a", "version": 2}, srv.url, "a", "")
			if !errors.Is(err, fsx.ErrNotDurable) {
				t.Fatalf("Put = %v, want fsx.ErrNotDurable", err)
			}
			<-flushed
			var versions []any
			for _, q := range srv.reqs() {
				versions = append(versions, q.Body["version"])
			}
			want := []any(nil)
			if replacing {
				want = []any{1.0}
			}
			if !reflect.DeepEqual(versions, want) || s.Count() != 0 {
				t.Errorf("sent versions %v, want %v; %d left", versions, want, s.Count())
			}
		})
	}
}

// The server took the item, but its file could not be removed: it is still
// queued, so the flush says it waits (and sends it again next time).
func TestASentItemWhoseFileCannotBeRemovedStillWaits(t *testing.T) {
	srv := newServer(t, 0)
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	old := removeFile
	removeFile = func(string) error { return errors.New("operation not permitted") }
	t.Cleanup(func() { removeFile = old })
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(r.Sent) != 1 || r.Waiting != 1 || s.Count() != 1 || !strings.Contains(log.String(), "could not be removed") {
		t.Errorf("result %+v, %d left, log %q", r, s.Count(), log.String())
	}
}

// A refusal that cannot be moved to rejected/ leaves the item queued: the
// flush counts it as waiting and says what to fix.
func TestARefusedItemThatCannotBeMovedStillWaits(t *testing.T) {
	srv := newServer(t, 0, answer{status: 422, body: `{"error":{"message":"bad"}}`})
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	if err := os.WriteFile(filepath.Join(s.Dir, "rejected"), []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if len(r.Rejected) != 1 || r.Waiting != 1 || s.Count() != 1 || !strings.Contains(log.String(), "stays in the outbox") {
		t.Errorf("result %+v, %d left, log %q", r, s.Count(), log.String())
	}
}

// Every way an item can fail to reach rejected/ leaves it queued, counted
// as waiting, and says which file and why: a file that is not an item, a
// path that cannot be sent, a refusal, and the last preview try.
func TestEveryFailedMoveToRejectedIsCountedAndNamed(t *testing.T) {
	srv := newServer(t, 0, answer{status: 404, body: "{}"}, answer{status: 422, body: `{"error":{"message":"bad"}}`})
	log := captureSaid(t)
	s, _ := newStore(t)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	notItem := filepath.Join(s.Dir, "0000000000000000001-print-notanitem.json")
	if err := os.WriteFile(notItem, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeItem(t, s, "0000000000000000002-print-badpath.json", Item{Kind: "print", Key: "badpath", Method: "POST",
		Path: "/v1/../x", Label: "badpath", Server: srv.url, CreatedAt: nowUTC(), Body: json.RawMessage(`{}`)})
	writeItem(t, s, "0000000000000000003-preview-last.json", Item{Kind: "preview", Key: "last", Method: "PUT",
		Path: "/v1/printers/p/jobs/last/preview", Label: "last", Server: srv.url, CreatedAt: nowUTC(),
		Attempts: PreviewTries - 1, Body: json.RawMessage(`{}`)})
	writeItem(t, s, "0000000000000000004-print-refused.json", Item{Kind: "print", Key: "refused", Method: "POST",
		Path: "/v1/prints", Label: "refused", Server: srv.url, CreatedAt: nowUTC(), Body: json.RawMessage(`{}`)})
	if err := os.WriteFile(filepath.Join(s.Dir, "rejected"), []byte("not a folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if r.Waiting != 4 || s.Count() != 4 {
		t.Errorf("waiting %d, %d left; result %+v", r.Waiting, s.Count(), r)
	}
	for _, want := range []string{"0000000000000000001-print-notanitem.json is not an outbox item", "badpath was not sent",
		"plate image last still has no print", "the server refused saved print refused"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not say %q: %q", want, log.String())
		}
	}
	if got := strings.Count(log.String(), "stays in the outbox"); got != 4 {
		t.Errorf("%d warnings for 4 stuck items: %q", got, log.String())
	}
}

// fsx.TryLock also fails on a folder it will not use. That is not "another
// process is sending".
func TestAFolderThatCannotBeUsedIsReportedNotCalledBusy(t *testing.T) {
	srv := newServer(t, 0)
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	real := s.Dir + "-real"
	if err := os.Rename(s.Dir, real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, s.Dir); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	// Unix says so through ELOOP ("symbolic link"), Windows through the
	// folder check ("is a link").
	link := strings.Contains(r.Stopped, "symbolic link") || strings.Contains(r.Stopped, "is a link")
	if r.Locked || !strings.Contains(r.Stopped, "cannot use the outbox") || !link ||
		r.Waiting != 1 || len(srv.reqs()) != 0 {
		t.Errorf("result %+v, %d requests", r, len(srv.reqs()))
	}
	if !strings.Contains(log.String(), "cannot use the outbox") {
		t.Errorf("log %q", log.String())
	}
}

func TestRetryAfterIsFiniteAndBounded(t *testing.T) {
	for header, want := range map[string]time.Duration{
		"120": 120 * time.Second, "0": 0, "1.5": 1500 * time.Millisecond, "": 60 * time.Second, "soon": 60 * time.Second,
		"inf": 60 * time.Second, "+Inf": 60 * time.Second, "nan": 60 * time.Second, "-5": 60 * time.Second,
		"1e300": maxRetryAfter, "99999": maxRetryAfter, "1800": maxRetryAfter,
	} {
		if got := parseRetryAfter(header); got != want {
			t.Errorf("Retry-After %q = %v, want %v", header, got, want)
		}
	}
}

func TestAHugeRetryAfterFromTheServerIsCapped(t *testing.T) {
	srv := newServer(t, 0, answer{status: 429, body: "{}", header: map[string]string{"Retry-After": "1e300"}})
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if r.RetryAfter != maxRetryAfter {
		t.Errorf("RetryAfter %v", r.RetryAfter)
	}
}

// An item that goes away while its send is in flight is not queued any more.
func TestAnItemClearedDuringAFailedSendIsNotWaiting(t *testing.T) {
	srv := newServer(t, 0, answer{status: 503, body: "{}"})
	release := srv.hold()
	defer release()
	s, _ := newStore(t)
	file := s.put(t, "print", "a", srv.url, "")
	done := make(chan FlushResult, 1)
	go func() { done <- s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"}) }()
	<-srv.started
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	release()
	if r := <-done; r.Waiting != 0 || s.Count() != 0 {
		t.Errorf("result %+v, %d left", r, s.Count())
	}
}

// The attempt count that cannot be written is said, and the item waits.
func TestAnAttemptThatCannotBeNotedIsSaid(t *testing.T) {
	srv := newServer(t, 0, answer{status: 503, body: "{}"})
	log := captureSaid(t)
	s, _ := newStore(t)
	s.put(t, "print", "a", srv.url, "")
	old := writeFile
	writeFile = func(string, []byte) error { return errors.New("disk full") }
	t.Cleanup(func() { writeFile = old })
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if r.Waiting != 1 || !strings.Contains(log.String(), "could not note the attempt on saved print a (disk full)") {
		t.Errorf("result %+v, log %q", r, log.String())
	}
}

// An item the server refused stays known as not sent after its file is
// deleted: by the cap on rejected/, by ClearRejected, or by a clear of
// another server's items. One sent is never in that record, and one put
// back in the queue leaves it.
func TestARefusedItemIsKnownAfterItsFileIsGone(t *testing.T) {
	answers := make([]answer, 4)
	for i := range answers {
		answers[i] = answer{status: 400, body: "{}"}
	}
	answers[3] = answer{status: 201, body: `{"id":"p1"}`}
	srv := newServer(t, 0, answers...)
	captureSaid(t)
	s, _ := newStore(t)
	s.MaxRejected = 1
	var names []string
	for _, k := range []string{"a", "b", "c", "d"} {
		names = append(names, filepath.Base(s.put(t, "print", k, srv.url, "")))
	}
	other := filepath.Base(s.put(t, "print", "other", "https://old.example", ""))
	s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	want := map[string]string{names[0]: NotSentRefused, names[1]: NotSentRefused, names[2]: NotSentRefused}
	if got := s.NotSent(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after the flush %v, want %v", got, want)
	}
	if err := s.Requeue(names[2]); err != nil {
		t.Fatal(err)
	}
	delete(want, names[2])
	if _, err := s.ClearRejected(); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Command(context.Background(), []string{"clear", "--other-servers"}, s, srv.url, "tok", &out, &errOut); code != 0 {
		t.Fatalf("clear: %d %s", code, errOut.String())
	}
	want[other] = NotSentCleared
	if got := s.NotSent(); !reflect.DeepEqual(got, want) {
		t.Errorf("after the clears %v, want %v", got, want)
	}
}

// The record keeps the newest names only.
func TestTheNotSentRecordIsCapped(t *testing.T) {
	s, _ := newStore(t)
	lock, err := s.lockQueue(time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range maxNotSent + 5 {
		s.noteNotSent([]string{fmt.Sprintf("%019d-print-x.json", i)}, NotSentRefused)
	}
	_ = lock.Unlock()
	got := s.NotSent()
	if len(got) != maxNotSent || got[fmt.Sprintf("%019d-print-x.json", 4)] != "" || got[fmt.Sprintf("%019d-print-x.json", 5)] == "" {
		t.Errorf("%d names kept", len(got))
	}
}
