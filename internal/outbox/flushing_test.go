package outbox

import (
	"path/filepath"
	"testing"

	"github.com/layerdeck/cli/internal/fsx"
)

func TestFlushingIsWhileTheFlushLockIsHeld(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "outbox"), nil)
	if s.Flushing() {
		t.Error("a missing outbox flushes")
	}
	if err := s.ensureDir(); err != nil {
		t.Fatal(err)
	}
	if s.Flushing() {
		t.Error("an idle outbox flushes")
	}
	held, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Flushing() {
		t.Error("a held flush lock is not a flush")
	}
	if err := held.Unlock(); err != nil {
		t.Fatal(err)
	}
	if s.Flushing() {
		t.Error("the flush lock was not released")
	}
}
