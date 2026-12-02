package outbox

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
)

func TestItemsArePrivateAndNeverHoldTheToken(t *testing.T) {
	s, _ := newStore(t)
	file := s.put(t, "print", "abc\nPlate 1", "https://x.example/", "")
	item, err := ReadItem(file)
	if err != nil {
		t.Fatal(err)
	}
	if item.Format != Format || item.Server != "https://x.example" || item.Attempts != 0 || item.CreatedAt == "" {
		t.Errorf("item %+v", item)
	}
	if !strings.HasSuffix(filepath.Base(file), "-print-"+keyHash("abc\nPlate 1")+".json") || len(filepath.Base(file)) != 19+len("-print-")+16+len(".json") {
		t.Errorf("name %s", filepath.Base(file))
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(file)
		dir, _ := os.Stat(s.Dir)
		if st.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
			t.Errorf("modes %v %v", st.Mode().Perm(), dir.Mode().Perm())
		}
	}
}

// An item names its server in one canonical form, and never with a user
// name or password: a credential in the address would sit in the queue
// and show in every listing. A path that could leave the server is not
// saved either.
func TestAnItemKeepsOnlyACanonicalServerAndASafePath(t *testing.T) {
	s, _ := newStore(t)
	file, err := s.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "HTTPS://X.Example:443/", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	if item, _ := ReadItem(file); item.Server != "https://x.example" {
		t.Errorf("server %q", item.Server)
	}
	var invalid *api.InvalidServerError
	if _, err := s.Put("print", "c", "POST", "/v1/prints", map[string]any{}, "https://u:SENTINEL@x.example", "c", ""); !errors.As(err, &invalid) ||
		strings.Contains(err.Error(), "SENTINEL") {
		t.Errorf("a server with a password: %v", err)
	}
	var badPath *api.InvalidPathError
	if _, err := s.Put("print", "p", "POST", "@127.0.0.2:9/v1/prints", map[string]any{}, "https://x.example", "p", ""); !errors.As(err, &badPath) {
		t.Errorf("a path that leaves the server: %v", err)
	}
	if len(s.Files()) != 1 {
		t.Errorf("files %v, want only the first item", s.Files())
	}
	if putLockName != state.QueueLockName {
		t.Errorf("the write lock %q is not the one a server switch takes (%q)", putLockName, state.QueueLockName)
	}
}

func TestATornTempFileIsNotAnItem(t *testing.T) {
	s, _ := newStore(t)
	_ = os.MkdirAll(s.Dir, 0o700)
	_ = os.WriteFile(filepath.Join(s.Dir, ".0001-print-x.json.abc.tmp"), []byte(`{"form`), 0o600)
	if len(s.Files()) != 0 {
		t.Errorf("files %v", s.Files())
	}
}

func TestASecondCopyReplacesTheFirstInPlace(t *testing.T) {
	s, _ := newStore(t)
	for _, k := range []string{"a", "b", "c"} {
		s.put(t, "print", k, "https://x.example", "")
	}
	first := s.Files()[0]
	before, _ := ReadItem(first)
	if _, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{"key": "a", "again": true}, "https://x.example", "a", ""); err != nil {
		t.Fatal(err)
	}
	if s.Files()[0] != first || len(s.Files()) != 3 {
		t.Fatalf("files %v", s.Files())
	}
	after, _ := ReadItem(first)
	if after.CreatedAt != before.CreatedAt || !strings.Contains(string(after.Body), `"again":true`) {
		t.Errorf("replaced item %+v", after)
	}
}

// The hook passes printhook.Encode's bytes: Python's float spelling must
// reach the server unchanged.
func TestARawBodyIsKeptByteForByte(t *testing.T) {
	s, _ := newStore(t)
	body := json.RawMessage(`{"filament_used_g":0.0,"big":1e+16,"name":"café <b>"}`)
	file, err := s.Put("print", "k", "POST", "/v1/prints", body, "https://x.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	item, err := ReadItem(file)
	if err != nil || string(item.Body) != string(body) {
		t.Errorf("body %s, %v", item.Body, err)
	}
}

// Python 1.6.12 writes a float that is not finite as NaN (estimated_g:NaN),
// which encoding/json refuses. The body is kept byte for byte all the same,
// and a body Python could not read either is refused before anything is
// written.
func TestABodyWithPythonsNaNIsKeptByteForByte(t *testing.T) {
	s, _ := newStore(t)
	body := json.RawMessage(`{"consumptions":[{"slot":0,"estimated_g":NaN,"filament":{}}],"low":-Infinity,"x":0.0}`)
	file, err := s.Put("print", "k", "POST", "/v1/prints", body, "https://x.example", "k", "")
	if err != nil {
		t.Fatal(err)
	}
	item, err := ReadItem(file)
	if err != nil || string(item.Body) != string(body) {
		t.Fatalf("body %s, %v", item.Body, err)
	}
	if raw, _ := os.ReadFile(file); !strings.Contains(string(raw), `"body":`+string(body)+`}`) {
		t.Errorf("item file %s", raw)
	}
	for _, bad := range []string{`{"a":}`, `{"a":nan}`, `{"a":1} x`, ``} {
		if _, err := s.Put("print", "bad", "POST", "/v1/prints", json.RawMessage(bad), "https://x.example", "bad", ""); err == nil {
			t.Errorf("body %q was saved", bad)
		}
	}
	if len(s.Files()) != 1 {
		t.Errorf("files %v", s.Files())
	}
}

// One plate sliced for two servers is two prints: the second never
// replaces the first, and a reslice replaces only its own server's copy.
func TestAResliceForAnotherServerNeverReplacesItsWaitingPrint(t *testing.T) {
	s, _ := newStore(t)
	put := func(server string, n int) string {
		t.Helper()
		file, err := s.Put("print", "same", "POST", "/v1/prints", map[string]any{"n": n}, server, "same", "")
		if err != nil {
			t.Fatal(err)
		}
		return file
	}
	a := put("https://a.example", 1)
	b := put("https://b.example", 2)
	if a == b || len(s.Files()) != 2 {
		t.Fatalf("files %v", s.Files())
	}
	if again := put("HTTPS://A.example:443/", 3); again != a || len(s.Files()) != 2 {
		t.Fatalf("the reslice for a went to %s; files %v", again, s.Files())
	}
	for file, want := range map[string]string{a: `{"n":3}`, b: `{"n":2}`} {
		if item, err := ReadItem(file); err != nil || string(item.Body) != want {
			t.Errorf("%s: %+v, %v; want body %s", filepath.Base(file), item, err, want)
		}
	}
}

// Two processes saving the same print at once: the write lock makes the
// second one see the first one's file and replace it.
func TestTwoWritersOfOneKeyLeaveOneItem(t *testing.T) {
	s, _ := newStore(t)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			other := New(s.Dir, s.Client) // another process's view of the folder
			if _, err := other.Put("print", "same", "POST", "/v1/prints", map[string]any{"n": i}, "https://x.example", "same", ""); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if files := s.Files(); len(files) != 1 {
		t.Errorf("%d items for one key: %v", len(files), files)
	}
}

func TestPutWaitsForAnotherWriterThenGivesUp(t *testing.T) {
	s, _ := newStore(t)
	held, err := fsx.TryLock(filepath.Join(s.Dir, putLockName), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.PutWait = 50 * time.Millisecond
	if _, err := s.Put("print", "a", "POST", "/v1/prints", map[string]any{}, "https://x.example", "a", ""); !errors.Is(err, fsx.ErrBusy) {
		t.Errorf("Put under another writer's lock: %v, want fsx.ErrBusy", err)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	s.put(t, "print", "a", "https://x.example", "")
	if s.Count() != 1 {
		t.Errorf("%d items", s.Count())
	}
}

func TestPastTheCapPreviewsGoFirstAndPrintsStay(t *testing.T) {
	log := captureLog(t)
	s, _ := newStore(t)
	s.MaxItems = 3
	s.put(t, "preview", "p1", "https://x.example", "")
	s.put(t, "print", "a", "https://x.example", "")
	s.put(t, "preview", "p2", "https://x.example", "")
	s.put(t, "print", "b", "https://x.example", "") // 4 > 3: the oldest preview goes
	if got := s.itemKeys(t, s.Files()); !reflect.DeepEqual(got, []string{"a", "p2", "b"}) {
		t.Errorf("after b: %v", got)
	}
	s.put(t, "print", "c", "https://x.example", "")
	s.put(t, "print", "d", "https://x.example", "")
	if got := s.itemKeys(t, s.Files()); !reflect.DeepEqual(got, []string{"a", "b", "c", "d"}) {
		t.Errorf("after d: %v", got)
	}
	if !strings.Contains(log.String(), "prints and print events are kept") {
		t.Errorf("log %q", log.String())
	}
}

func TestABigPreviewIsNotKept(t *testing.T) {
	s, _ := newStore(t)
	s.MaxPreview = 100
	if _, err := s.Put("preview", "p/1", "PUT", "/x", map[string]any{"data_b64": strings.Repeat("x", 200)}, "https://x.example", "p", ""); !errors.Is(err, ErrNotKept) {
		t.Errorf("err %v", err)
	}
	if len(s.Files()) != 0 {
		t.Error("kept")
	}
}

func TestItemsWrittenByPythonAreRead(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "python", "outbox", "*.json"))
	if len(files) != 3 {
		t.Fatalf("%d Python items: run devbox run -- task parity:golden", len(files))
	}
	var kinds []string
	for _, f := range files {
		item, err := ReadItem(f)
		if err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		kinds = append(kinds, item.Kind)
		if wantName := item.Kind + "-" + keyHash(item.Key) + ".json"; !strings.HasSuffix(f, wantName) {
			t.Errorf("%s is not named by Python's rule (%s)", f, wantName)
		}
	}
	if !reflect.DeepEqual(kinds, []string{"print", "event", "print"}) {
		t.Errorf("kinds %v", kinds)
	}
	rejected, _ := filepath.Glob(filepath.Join("..", "..", "testdata", "python", "outbox", "rejected", "*.json"))
	if len(rejected) != 1 {
		t.Fatalf("rejected %v", rejected)
	}
	if item, err := ReadItem(rejected[0]); err != nil || item.Rejected == nil || item.Rejected.Status != 422 {
		t.Errorf("rejected item %+v, %v", item, err)
	}
}

// notDurable makes every write land on disk and then report that the folder
// sync failed, as a full or failing disk does.
func notDurable(t *testing.T) {
	t.Helper()
	real := writeFile
	writeFile = func(path string, data []byte) error {
		if err := real(path, data); err != nil {
			return err
		}
		return fsx.ErrNotDurable
	}
	t.Cleanup(func() { writeFile = real })
}

// An item whose folder sync failed is taken back before the write lock is
// let go: a new one is removed, a replaced one is restored.
func TestAnItemThatIsNotDurableIsTakenBack(t *testing.T) {
	log := captureLog(t)
	s, _ := newStore(t)
	kept := s.put(t, "print", "old", "https://x.example", "")
	notDurable(t)
	if _, err := s.Put("print", "new", "POST", "/v1/prints", map[string]any{}, "https://x.example", "new", ""); !errors.Is(err, fsx.ErrNotDurable) {
		t.Fatalf("Put = %v, want fsx.ErrNotDurable", err)
	}
	if files := s.Files(); len(files) != 1 || files[0] != kept {
		t.Errorf("files %v, want only the first item", files)
	}
	before, _ := os.ReadFile(kept)
	if _, err := s.Put("print", "old", "POST", "/v1/prints", map[string]any{"again": true}, "https://x.example", "old", ""); !errors.Is(err, fsx.ErrNotDurable) {
		t.Fatalf("replacing Put = %v, want fsx.ErrNotDurable", err)
	}
	if after, _ := os.ReadFile(kept); string(after) != string(before) {
		t.Errorf("the replaced item is %s, want it restored to %s", after, before)
	}
	if strings.Contains(log.String(), "could not take back") {
		t.Errorf("log %q", log.String())
	}
}

// A reader that may send an item waits for the write lock, so it never sees
// a file between its rename and its take-back.
func TestReadPublishedWaitsForTheWriteLock(t *testing.T) {
	s, _ := newStore(t)
	file := s.put(t, "print", "a", "https://x.example", "")
	held, err := fsx.TryLock(filepath.Join(s.Dir, putLockName), 0)
	if err != nil {
		t.Fatal(err)
	}
	s.PutWait = 50 * time.Millisecond
	if _, err := s.readPublished(file, time.Time{}); !errors.Is(err, fsx.ErrBusy) {
		t.Errorf("readPublished under a writer's lock: %v, want fsx.ErrBusy", err)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	raw, err := s.readPublished(file, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if item, err := decodeItem(raw, "a"); err != nil || item.Key != "a" {
		t.Errorf("item %+v, %v", item, err)
	}
}

// Python's json.dumps writes ASCII only (ensure_ascii), and Python reads an
// item with the locale's encoding: a raw UTF-8 byte (Cyrillic "с" is D1 81)
// is unreadable under cp1252. The escaped texts below are what
// python3 -I -c 'import json; print(json.dumps(s))' writes for each string.
func TestAnItemFileIsAsciiLikePythons(t *testing.T) {
	s, _ := newStore(t)
	cases := []struct{ plain, python string }{
		{"Принт с", `"\u041f\u0440\u0438\u043d\u0442 \u0441"`},
		{"印刷 プレート", `"\u5370\u5237 \u30d7\u30ec\u30fc\u30c8"`},
		{"print \U0001f5a8 plate", `"print \ud83d\udda8 plate"`},
		{"caf\u00e9 <b> & \u2028 \x7f \x01", `"caf\u00e9 <b> & \u2028 \u007f \u0001"`},
	}
	for _, c := range cases {
		if got, err := encode(c.plain); err != nil || string(got) != c.python {
			t.Errorf("encode(%q) = %s, %v; want %s", c.plain, got, err, c.python)
		}
	}
	cyrillic, cjk, emoji, mixed := cases[0], cases[1], cases[2], cases[3]
	file, err := s.Put("print", cyrillic.plain+"|"+emoji.plain, "POST", "/v1/prints", map[string]any{"name": cjk.plain}, "https://x.example", mixed.plain, "")
	if err != nil {
		t.Fatal(err)
	}
	item, err := ReadItem(file)
	if err != nil {
		t.Fatal(err)
	}
	item.LastError = cjk.plain + emoji.plain
	data, err := encodeItem(*item)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(file)
	for i, c := range raw {
		if c >= 0x80 {
			t.Fatalf("byte %d of the item is %#x: %s", i, c, raw)
		}
	}
	got, err := ReadItem(file)
	if err != nil {
		t.Fatal(err)
	}
	if got.Key != cyrillic.plain+"|"+emoji.plain || got.Label != mixed.plain || got.LastError != cjk.plain+emoji.plain {
		t.Errorf("item %+v", got)
	}
	for _, want := range []string{
		`"key":"\u041f\u0440\u0438\u043d\u0442 \u0441|print \ud83d\udda8 plate"`,
		`"label":` + mixed.python,
		`"last_error":"\u5370\u5237 \u30d7\u30ec\u30fc\u30c8print \ud83d\udda8 plate"`,
		`"body":{"name":` + cjk.python + `}`,
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("item lacks %s: %s", want, raw)
		}
	}
}

// The size caps measure the file as written, escapes included.
func TestTheCapsMeasureTheEscapedItem(t *testing.T) {
	s, _ := newStore(t)
	s.MaxPreview = 500
	// 100 runes are 200 bytes as UTF-8 and 600 as \uXXXX; the rest of the item
	// is about 200 bytes, so only the escaped item is over the cap.
	if _, err := s.Put("preview", "p/1", "PUT", "/x", map[string]any{"data_b64": strings.Repeat("с", 100)}, "https://x.example", "p", ""); !errors.Is(err, ErrNotKept) {
		t.Errorf("err %v, want ErrNotKept", err)
	}
}
