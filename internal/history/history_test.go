package history

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/layerdeck/cli/internal/state"
)

func grams(g float64) *float64 { return &g }

func isWindows() bool { return runtime.GOOS == "windows" }

// fresh gives the test a state folder of its own.
func fresh(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_STATE_HOME", home)
}

func TestAppendKeepsEntriesNewestFirst(t *testing.T) {
	fresh(t)
	if got, err := Read(); err != nil || len(got) != 0 {
		t.Fatalf("no history yet: %v, %v", got, err)
	}
	first := Entry{From: FromSlicer, Title: "benchy plate 1", Printer: "Bambu Lab P1S", Grams: grams(12.5), Outbox: "1-print-ab.json"}
	second := Entry{At: "2026-12-13T10:00:00Z", From: FromPrinter, Title: "benchy", Printer: "Bench", Result: "completed"}
	for _, e := range []Entry{first, second} {
		if err := Append(e); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read()
	if err != nil || len(got) != 2 {
		t.Fatalf("Read: %v, %v", got, err)
	}
	if got[0].Title != "benchy" || got[0].Result != "completed" || got[0].At != second.At {
		t.Errorf("newest: %+v", got[0])
	}
	if got[1].At == "" || *got[1].Grams != 12.5 || got[1].Outbox != first.Outbox {
		t.Errorf("oldest: %+v", got[1])
	}
}

func TestTheOldestGoPastTheLimit(t *testing.T) {
	fresh(t)
	if err := Append(Entry{Title: "0"}); err != nil { // makes the folder
		t.Fatal(err)
	}
	var seed strings.Builder
	for i := range MaxEntries {
		fmt.Fprintf(&seed, `{"at":"2026-12-01T00:00:00Z","from":"printer","title":"%d"}`+"\n", i)
	}
	if err := os.WriteFile(Path(), []byte(seed.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range 5 {
		if err := Append(Entry{From: FromPrinter, Title: fmt.Sprint(MaxEntries + i)}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read()
	if err != nil || len(got) != MaxEntries {
		t.Fatalf("kept %d, %v", len(got), err)
	}
	if got[0].Title != fmt.Sprint(MaxEntries+4) || got[len(got)-1].Title != "5" {
		t.Errorf("kept %s to %s", got[len(got)-1].Title, got[0].Title)
	}
}

func TestTheHistoryIsPrivate(t *testing.T) {
	fresh(t)
	if err := Append(Entry{Title: "x"}); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(Path())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 && !isWindows() {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if dir, err := os.Stat(state.Dir()); err != nil || (dir.Mode().Perm()&0o077 != 0 && !isWindows()) {
		t.Errorf("state folder: %v %v", dir.Mode(), err)
	}
}

// Two writers at once: every entry is kept, because each holds the lock
// across its read and its write.
func TestWritersAtOnceLoseNothing(t *testing.T) {
	fresh(t)
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Go(func() {
			if err := Append(Entry{Title: fmt.Sprint(i)}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if got, _ := Read(); len(got) != 5 {
		t.Errorf("kept %d of 5", len(got))
	}
}

func TestABadLineIsSkippedAndClearRemovesAll(t *testing.T) {
	fresh(t)
	if err := Append(Entry{Title: "good"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(Path())
	if err := os.WriteFile(Path(), append([]byte("not json\n"), raw...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Append(Entry{Title: "after"}); err != nil {
		t.Fatal(err)
	}
	got, err := Read()
	if err != nil || len(got) != 2 {
		t.Fatalf("Read: %v, %v", got, err)
	}
	if raw, _ := os.ReadFile(Path()); strings.Contains(string(raw), "not json") {
		t.Errorf("the bad line was written back: %q", raw)
	}
	if err := Clear(); err != nil {
		t.Fatal(err)
	}
	if err := Clear(); err != nil {
		t.Errorf("a second Clear: %v", err)
	}
	if got, err := Read(); err != nil || len(got) != 0 {
		t.Errorf("after Clear: %v, %v", got, err)
	}
}

// A line past maxLine, with no end, is dropped like a bad one: the
// history is still read, and the next write leaves it out.
func TestAnOverlongLineIsDropped(t *testing.T) {
	fresh(t)
	if err := Append(Entry{Title: "before"}); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(Path(), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(strings.Repeat("x", maxLine+10)); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(); err != nil || len(got) != 1 || got[0].Title != "before" {
		t.Fatalf("Read: %v, %v", got, err)
	}
	if err := Append(Entry{Title: "after"}); err != nil {
		t.Fatal(err)
	}
	got, err := Read()
	if err != nil || len(got) != 2 || got[0].Title != "after" || got[1].Title != "before" {
		t.Fatalf("Read after: %v, %v", got, err)
	}
	if raw, _ := os.ReadFile(Path()); strings.Contains(string(raw), "xxx") {
		t.Errorf("the overlong line was written back")
	}
}

// AppendIf adds the entry only when current says, under the history's
// lock, that it still belongs to this account; a Clear before it wins.
func TestAppendIfSkipsAnotherAccountsEntry(t *testing.T) {
	fresh(t)
	if err := AppendIf(Entry{Title: "old"}, func() bool { return false }); !errors.Is(err, ErrOtherAccount) {
		t.Errorf("AppendIf: %v", err)
	}
	if err := AppendIf(Entry{Title: "kept"}, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(); err != nil || len(got) != 1 || got[0].Title != "kept" {
		t.Errorf("Read: %v, %v", got, err)
	}
}
