//go:build unix

package outbox

import (
	"os"
	"path/filepath"
	"testing"
)

func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
}

func TestAnUnreadableItemIsTriedAgainNextTime(t *testing.T) {
	skipIfRoot(t)
	py := pythonOutbox(t)
	files, _ := filepath.Glob(filepath.Join(py, "*-event-*.json"))
	if len(files) != 1 {
		t.Fatalf("event items %v", files)
	}
	if err := os.Chmod(files[0], 0o000); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)
	if n, err := s.ImportPython(py); n != 3 || err == nil {
		t.Errorf("first run: %d, %v; want 3 copied and an error", n, err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, ".python-imported")); err == nil {
		t.Error("marked done with an item unread")
	}
	if err := os.Chmod(files[0], 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportPython(py); n != 1 || err != nil {
		t.Errorf("second run: %d, %v; want only the item missed before", n, err)
	}
	if n, err := s.ImportPython(py); n != 0 || err != nil {
		t.Errorf("third run: %d, %v", n, err)
	}
	if s.Count() != 3 || len(s.RejectedFiles()) != 1 {
		t.Errorf("%d waiting, %d rejected", s.Count(), len(s.RejectedFiles()))
	}
}

// A copied item that was sent meanwhile is not copied again on the retry.
func TestARetriedImportDoesNotCopyASentItemAgain(t *testing.T) {
	skipIfRoot(t)
	py := pythonOutbox(t)
	files, _ := filepath.Glob(filepath.Join(py, "*-event-*.json"))
	if err := os.Chmod(files[0], 0o000); err != nil {
		t.Fatal(err)
	}
	s, _ := newStore(t)
	if _, err := s.ImportPython(py); err == nil {
		t.Fatal("no error with an item unread")
	}
	for _, f := range s.Files() {
		_ = os.Remove(f) // as if they had been sent
	}
	if err := os.Chmod(files[0], 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportPython(py); n != 1 || err != nil || s.Count() != 1 {
		t.Errorf("retry: %d, %v, %d waiting; want only the event", n, err, s.Count())
	}
}

// Python's folder is Python's: its mode stays as it is, and a symlink to a
// folder this user owns (a dotfiles setup) is followed.
func TestThePythonOutboxKeepsItsModeAndMayBeASymlink(t *testing.T) {
	t.Run("a 0755 folder", func(t *testing.T) {
		py := pythonOutbox(t)
		if err := os.Chmod(py, 0o755); err != nil {
			t.Fatal(err)
		}
		s, _ := newStore(t)
		if n, err := s.ImportPython(py); n != 4 || err != nil {
			t.Fatalf("ImportPython = %d, %v", n, err)
		}
		if st, _ := os.Stat(py); st.Mode().Perm() != 0o755 {
			t.Errorf("the Python outbox became %v", st.Mode().Perm())
		}
	})
	t.Run("a symlinked folder", func(t *testing.T) {
		py := pythonOutbox(t)
		link := filepath.Join(t.TempDir(), "outbox")
		if err := os.Symlink(py, link); err != nil {
			t.Fatal(err)
		}
		s, _ := newStore(t)
		if n, err := s.ImportPython(link); n != 4 || err != nil {
			t.Fatalf("ImportPython through a symlink = %d, %v", n, err)
		}
		if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
			t.Error("the symlink was replaced")
		}
	})
}

func TestAPythonOutboxThatCannotBeLookedAtIsTriedAgain(t *testing.T) {
	skipIfRoot(t)
	parent := t.TempDir()
	py := filepath.Join(parent, "outbox")
	copyTree(t, filepath.Join("..", "..", "testdata", "python", "outbox"), py)
	if err := os.Chmod(parent, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	s, _ := newStore(t)
	if n, err := s.ImportPython(py); n != 0 || err == nil {
		t.Errorf("ImportPython = %d, %v; want an error", n, err)
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportPython(py); n != 4 || err != nil {
		t.Errorf("after the folder became readable: %d, %v", n, err)
	}
}

// A progress file nobody can read stops the import, as a missing file would
// not. Root reads it, and the rewrite of a copied item's receipt would then
// succeed, so the test skips under root.
func TestAnUnreadableProgressFileStopsTheImport(t *testing.T) {
	skipIfRoot(t)
	captureLog(t)
	py := pythonOutbox(t)
	s, _ := newStore(t)
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	progress := filepath.Join(s.Dir, importProgress)
	if err := os.WriteFile(progress, []byte("1764583200000000000-print-6615f64e015eef1b.json\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportPython(py); n != 0 || err == nil {
		t.Fatalf("ImportPython = %d, %v; want nothing copied and an error", n, err)
	}
	if s.Count() != 0 || len(s.RejectedFiles()) != 0 {
		t.Errorf("copied with no record of what was copied: %d waiting, %d rejected", s.Count(), len(s.RejectedFiles()))
	}
	if _, err := os.Stat(filepath.Join(s.Dir, importMarker)); err == nil {
		t.Error("marked done with an unreadable progress file")
	}
	if err := os.Chmod(progress, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ImportPython(py); n != 3 || err != nil {
		t.Errorf("once readable: %d, %v; want the 3 items not in the record", n, err)
	}
}
