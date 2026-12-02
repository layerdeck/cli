package logx

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

func TestLinesAreTimestampedLikePythonLogging(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.txt")
	Setup(path)
	t.Cleanup(Close)
	Infof("recorded print %s", "p1")
	Warnf("the server answered %d", 500)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`^\d{4}-\d\d-\d\d \d\d:\d\d:\d\d,\d{3} INFO recorded print p1\n` +
		`\d{4}-\d\d-\d\d \d\d:\d\d:\d\d,\d{3} WARNING the server answered 500\n$`)
	if !want.Match(raw) {
		t.Errorf("log is %q", raw)
	}
}

func TestSetupAgainClosesTheFirstFile(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "a.txt"), filepath.Join(dir, "b.txt")
	Setup(first)
	Infof("one")
	Setup(second)
	t.Cleanup(Close)
	Infof("two")
	a, _ := os.ReadFile(first)
	b, _ := os.ReadFile(second)
	if !regexp.MustCompile(`INFO one\n$`).Match(a) || regexp.MustCompile(`two`).Match(a) {
		t.Errorf("first log %q", a)
	}
	if !regexp.MustCompile(`INFO two\n$`).Match(b) {
		t.Errorf("second log %q", b)
	}
}

func TestANewLogFileIsPrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX file mode")
	}
	path := filepath.Join(t.TempDir(), "log.txt")
	Setup(path)
	t.Cleanup(Close)
	Infof("one")
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := st.Mode().Perm(); mode != 0o600 {
		t.Errorf("mode %o, want 600", mode)
	}
}

func TestAnUnwritableLogIsNotAnError(t *testing.T) {
	// The log is best effort; a slice must not fail because of it.
	Setup(filepath.Join(t.TempDir(), "no", "such", "dir", "log.txt"))
	t.Cleanup(Close)
	Infof("dropped")
	Errorf("dropped too")
}
