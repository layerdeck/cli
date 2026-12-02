package outbox

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(to, rel), 0o700)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(to, rel), raw, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func snapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && filepath.Base(path) != ".lock" {
			raw, _ := os.ReadFile(path)
			out[path] = string(raw)
		}
		return nil
	})
	return out
}

func pythonOutbox(t *testing.T) string {
	t.Helper()
	py := filepath.Join(t.TempDir(), "outbox")
	copyTree(t, filepath.Join("..", "..", "testdata", "python", "outbox"), py)
	return py
}

func TestThePythonOutboxIsCopiedOnceAndLeftAsItWas(t *testing.T) {
	py := pythonOutbox(t)
	before := snapshot(t, py)
	s, _ := newStore(t)
	n, err := s.ImportPython(py)
	if err != nil || n != 4 {
		t.Fatalf("ImportPython = %d, %v; want the 3 waiting items and 1 rejected", n, err)
	}
	// The one for https://old.example is copied too: it waits apart and goes
	// only to its own server.
	if got := s.itemKeys(t, s.Files()); !reflect.DeepEqual(got, []string{"abc123\nPlate 1", "4f0c7a52/7/started", "old999\n"}) {
		t.Errorf("copied %q", got)
	}
	if len(s.RejectedFiles()) != 1 {
		t.Errorf("rejected %v", s.RejectedFiles())
	}
	if !reflect.DeepEqual(snapshot(t, py), before) {
		t.Error("the Python outbox was changed")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, ".python-imported")); err != nil {
		t.Errorf("no marker after a complete scan: %v", err)
	}
	// Once: a later Python item is Python's to send.
	_ = os.WriteFile(filepath.Join(py, "1764583200000009000-print-0000000000000000.json"),
		[]byte(`{"format":"layerdeck-outbox","kind":"print","key":"z","server":"https://api.layerdeck.net"}`), 0o600)
	if n, err := s.ImportPython(py); n != 0 || err != nil {
		t.Errorf("imported again: %d, %v", n, err)
	}
}

func TestAnItemForAnotherServerIsKeptForIt(t *testing.T) {
	srv := newServer(t, 0)
	py := pythonOutbox(t)
	s, _ := newStore(t)
	if _, err := s.ImportPython(py); err != nil {
		t.Fatal(err)
	}
	r := s.Flush(t.Context(), FlushOptions{Server: srv.url, Token: "tok"})
	if r.OtherServer != 3 || len(srv.reqs()) != 0 || s.Count() != 3 {
		t.Errorf("result %+v after %d requests", r, len(srv.reqs()))
	}
}

// No Python outbox yet is nothing to import now, and not "done": a queue
// Python makes later is still copied. The same holds for an empty one.
func TestNoPythonOutboxIsNothingToImport(t *testing.T) {
	t.Run("an empty or only-.lock folder", testAnEmptyPythonOutbox)
	s, _ := newStore(t)
	missing := filepath.Join(t.TempDir(), "outbox")
	if n, err := s.ImportPython(missing); n != 0 || err != nil {
		t.Errorf("ImportPython = %d, %v", n, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Error("the Python outbox folder was created")
	}
	if _, err := os.Stat(filepath.Join(s.Dir, ".python-imported")); !os.IsNotExist(err) {
		t.Errorf("marked done without a Python outbox: %v", err)
	}
	copyTree(t, filepath.Join("..", "..", "testdata", "python", "outbox"), missing)
	if n, err := s.ImportPython(missing); n != 4 || err != nil {
		t.Errorf("after Python made its outbox: %d, %v; want its 3 waiting items and 1 rejected", n, err)
	}
}

// testAnEmptyPythonOutbox is part of TestNoPythonOutboxIsNothingToImport.
// Python 1.6.12 makes its outbox folder on every flush, so an empty one, or
// one with only .lock in it, is normal: nothing to import yet, and no
// marker, so the first item Python saves later is still copied.
func testAnEmptyPythonOutbox(t *testing.T) {
	for name, files := range map[string][]string{"empty": nil, "only .lock": {".lock"}} {
		t.Run(name, func(t *testing.T) {
			s, _ := newStore(t)
			py := filepath.Join(t.TempDir(), "outbox")
			if err := os.MkdirAll(filepath.Join(py, "rejected"), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				if err := os.WriteFile(filepath.Join(py, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for range 2 {
				if n, err := s.ImportPython(py); n != 0 || err != nil {
					t.Errorf("ImportPython = %d, %v; want 0, nil", n, err)
				}
				if _, err := os.Stat(filepath.Join(s.Dir, ".python-imported")); !os.IsNotExist(err) {
					t.Fatalf("marked done with no item seen: %v", err)
				}
			}
			_ = os.WriteFile(filepath.Join(py, "1764583200000009000-print-0000000000000000.json"),
				[]byte(`{"format":"layerdeck-outbox","kind":"print","key":"z","server":"https://api.layerdeck.net"}`), 0o600)
			if n, err := s.ImportPython(py); n != 1 || err != nil {
				t.Errorf("after Python saved an item: %d, %v; want it copied", n, err)
			}
			if got := s.itemKeys(t, s.Files()); !reflect.DeepEqual(got, []string{"z"}) {
				t.Errorf("copied %q", got)
			}
			if _, err := os.Stat(filepath.Join(s.Dir, ".python-imported")); err != nil {
				t.Errorf("no marker after an item was copied: %v", err)
			}
		})
	}
}

func TestPythonDirIsNextToItsConfig(t *testing.T) {
	if got := PythonDir(filepath.Join("a", "b", "config.json")); got != filepath.Join("a", "b", "outbox") {
		t.Errorf("PythonDir = %q", got)
	}
}

// pythonItem writes one item into a Python outbox as Python 1.6.12's
// json.dumps writes it: spaces after , and :, and NaN for a float that is
// not finite.
func pythonItem(t *testing.T, py, name, server, body string) {
	t.Helper()
	if err := os.MkdirAll(py, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"format": "layerdeck-outbox", "kind": "print", "key": "` + name + `", "group": "", "label": "` + name + `", ` +
		`"method": "POST", "path": "/v1/prints", "server": "` + server + `", "created_at": "2026-12-01T10:00:00Z", ` +
		`"attempts": 0, "last_error": "", "body": ` + body + `}`
	if err := os.WriteFile(filepath.Join(py, "1764583200000000001-print-"+name+".json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A print Python queued with estimated_g NaN is copied, and its body
// reaches the server byte for byte, as Python would send it.
func TestAPythonPrintWithNaNIsCopiedAndSentByteForByte(t *testing.T) {
	srv := newServer(t, 0)
	py := filepath.Join(t.TempDir(), "outbox")
	const body = `{"source": "script", "consumptions": [{"slot": 0, "estimated_g": NaN, "filament": {}}]}`
	pythonItem(t, py, "nan", srv.url, body)
	s, _ := newStore(t)
	if n, err := s.ImportPython(py); n != 1 || err != nil {
		t.Fatalf("ImportPython = %d, %v", n, err)
	}
	r := s.Flush(context.Background(), FlushOptions{Server: srv.url, Token: "tok"})
	if got := srv.reqs(); len(got) != 1 || string(got[0].Raw) != body || len(r.Sent) != 1 || s.Count() != 0 {
		t.Errorf("sent %q, result %+v", got, r)
	}
}

// An imported item whose server carries a user name, password or query is
// never sent, and its address is never copied as it was: it goes to
// rejected/ with the server shown without them. Python's file stays.
func TestAPythonItemWhoseServerHoldsACredentialIsRejectedWithoutIt(t *testing.T) {
	py := filepath.Join(t.TempDir(), "outbox")
	pythonItem(t, py, "password", "https://u:SENTINEL@x.example", `{}`)
	pythonItem(t, py, "query", "https://x.example/?k=SENTINEL", `{}`)
	before := snapshot(t, py)
	s, _ := newStore(t)
	if n, err := s.ImportPython(py); n != 2 || err != nil {
		t.Fatalf("ImportPython = %d, %v", n, err)
	}
	if s.Count() != 0 || len(s.RejectedFiles()) != 2 {
		t.Errorf("%d waiting, rejected %v", s.Count(), s.RejectedFiles())
	}
	for path, text := range snapshot(t, s.Dir) {
		if strings.Contains(text, "SENTINEL") {
			t.Errorf("%s holds the credential: %s", path, text)
		}
	}
	for _, f := range s.RejectedFiles() {
		if item, err := ReadItem(f); err != nil || !strings.HasPrefix(item.Server, "https://x.example") || item.Rejected == nil {
			t.Errorf("%s: %+v, %v", f, item, err)
		}
	}
	if !reflect.DeepEqual(snapshot(t, py), before) {
		t.Error("the Python outbox was changed")
	}
}

// An importer that waited for the locks while another one finished copies
// nothing: the marker is looked at again under the locks.
func TestAnImporterThatWaitedLooksAtTheMarkerAgain(t *testing.T) {
	py := pythonOutbox(t)
	s, _ := newStore(t)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := fsx.LockForeign(filepath.Join(py, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := New(s.Dir, s.Client).ImportPython(py)
		done <- result{n, err}
	}()
	time.Sleep(200 * time.Millisecond) // it saw no marker and waits for Python's lock
	// Meanwhile another importer finished, and its items were sent.
	if err := os.WriteFile(filepath.Join(s.Dir, importMarker), []byte("done\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	if r := <-done; r.n != 0 || r.err != nil || s.Count() != 0 {
		t.Errorf("the waiting importer: %d, %v; %d items", r.n, r.err, s.Count())
	}
}

// Each receipt is durable before its item can be sent: a run that dies
// right after copying an item (the locks go with the process), followed by
// a flush that sends it, never leads to a second copy.
func TestACopiedItemIsNeverCopiedAgainAfterACrash(t *testing.T) {
	py := pythonOutbox(t)
	s, _ := newStore(t)
	old := writeFile
	writeFile = func(path string, data []byte) error {
		if err := fsx.WriteAtomic(path, data); err != nil {
			return err
		}
		panic("the process dies here")
	}
	func() {
		defer func() { _ = recover() }()
		_, _ = s.ImportPython(py)
	}()
	writeFile = old
	sent := s.itemKeys(t, s.Files())
	if len(sent) != 1 {
		t.Fatalf("copied before the crash: %v", sent)
	}
	for _, f := range s.Files() {
		_ = os.Remove(f) // sent
	}
	if n, err := s.ImportPython(py); n != 3 || err != nil {
		t.Fatalf("after the crash: %d, %v; want the 3 items not copied yet", n, err)
	}
	for _, key := range s.itemKeys(t, s.Files()) {
		if key == sent[0] {
			t.Errorf("%q was copied again after it was sent", key)
		}
	}
}

// The done marker is written before the receipts go: when it cannot be
// written, the receipts stay, and an item copied and sent meanwhile is not
// copied again.
func TestAMarkerThatCannotBeWrittenKeepsTheReceipts(t *testing.T) {
	py := pythonOutbox(t)
	s, _ := newStore(t)
	old := writeFile
	writeFile = func(path string, data []byte) error {
		if filepath.Base(path) == importMarker {
			return errors.New("no space left on device")
		}
		return old(path, data)
	}
	if n, err := s.ImportPython(py); n != 4 || err == nil {
		t.Fatalf("ImportPython = %d, %v; want 4 copied and an error", n, err)
	}
	writeFile = old
	for _, f := range s.Files() {
		_ = os.Remove(f) // sent
	}
	if n, err := s.ImportPython(py); n != 0 || err != nil || s.Count() != 0 {
		t.Errorf("the next run: %d, %v, %d waiting", n, err, s.Count())
	}
	if _, err := os.Stat(filepath.Join(s.Dir, importMarker)); err != nil {
		t.Errorf("no marker after the next run: %v", err)
	}
}

// With a deadline the copy stops at it and goes on next run, without
// copying anything twice: a long Python queue never eats the hook's budget
// for the current print.
func TestTheImportStopsAtItsDeadlineAndGoesOnNextRun(t *testing.T) {
	py := pythonOutbox(t)
	s, _ := newStore(t)
	if n, err := s.ImportPythonBy(py, time.Now()); n != 0 || err == nil {
		t.Fatalf("with no time left: %d, %v; want nothing copied and an error", n, err)
	}
	old := writeFile
	writeFile = func(path string, data []byte) error {
		time.Sleep(150 * time.Millisecond) // a slow disk
		return old(path, data)
	}
	n, err := s.ImportPythonBy(py, time.Now().Add(250*time.Millisecond))
	writeFile = old
	if n < 1 || n > 3 || err == nil {
		t.Fatalf("a short deadline: %d, %v; want part of the queue and an error", n, err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, importMarker)); err == nil {
		t.Error("marked done part way")
	}
	rest, err := s.ImportPython(py)
	if err != nil || n+rest != 4 || s.Count() != 3 || len(s.RejectedFiles()) != 1 {
		t.Errorf("the next run: %d more, %v; %d waiting, %d rejected", rest, err, s.Count(), len(s.RejectedFiles()))
	}
}

// Only a missing progress file means nothing was copied before. One that
// cannot be read (a folder stands in for an I/O error, as uid 1000 and as
// root) or is not a list of item names copies nothing and writes no marker,
// so an item copied, sent and removed is never copied again; once the file
// can be used the import goes on.
func TestAProgressFileThatCannotBeUsedStopsTheImportAndIsTriedAgain(t *testing.T) {
	captureLog(t)
	for name, make := range map[string]func(path string) error{
		"cannot be read": func(path string) error { return os.Mkdir(path, 0o700) },
		"not a list":     func(path string) error { return os.WriteFile(path, []byte("{\"oops\":\n"), 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			py := pythonOutbox(t)
			s, _ := newStore(t)
			if err := os.MkdirAll(s.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			progress := filepath.Join(s.Dir, importProgress)
			if err := make(progress); err != nil {
				t.Fatal(err)
			}
			if n, err := s.ImportPython(py); n != 0 || err == nil {
				t.Fatalf("ImportPython = %d, %v; want nothing copied and an error", n, err)
			}
			if s.Count() != 0 || len(s.RejectedFiles()) != 0 {
				t.Errorf("copied with no record of what was copied: %d waiting, %d rejected", s.Count(), len(s.RejectedFiles()))
			}
			if _, err := os.Stat(filepath.Join(s.Dir, importMarker)); err == nil {
				t.Error("marked done with an unusable progress file")
			}
			if err := os.RemoveAll(progress); err != nil {
				t.Fatal(err)
			}
			if n, err := s.ImportPython(py); n != 4 || err != nil {
				t.Errorf("once the file is usable: %d, %v; want all 4", n, err)
			}
		})
	}
}

// copiedBefore reads only a missing progress file as "nothing copied": any
// other read error is an error and no list.
func TestCopiedBeforeIsAnErrorWhenTheProgressFileCannotBeRead(t *testing.T) {
	s, _ := newStore(t)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if done, err := s.copiedBefore(); err != nil || len(done) != 0 || done == nil {
		t.Errorf("no progress file: %v, %v; want an empty list and no error", done, err)
	}
	if err := os.Mkdir(filepath.Join(s.Dir, importProgress), 0o700); err != nil {
		t.Fatal(err)
	}
	if done, err := s.copiedBefore(); err == nil || done != nil {
		t.Errorf("a folder at the progress path: %v, %v; want an error and no list", done, err)
	}
}
