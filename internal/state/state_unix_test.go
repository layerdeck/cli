//go:build unix

package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/layerdeck/cli/internal/fsx"
)

func TestClearNeverDeletesThroughASymlinkedStateFolder(t *testing.T) {
	freshState(t)
	dir := Dir()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "documents")
	if err := os.MkdirAll(filepath.Join(target, "outbox"), 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(target, "outbox", "1-print-a.json")
	if err := os.WriteFile(keep, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(dir) })
	// Clear checks the root itself, whoever took the lock.
	held, err := fsx.TryLock(filepath.Join(t.TempDir(), ".put.lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	var unsafe *fsx.UnsafeDirError
	if _, err := Clear(held, ClearOptions{Owns: func(string) bool { return true }}); !errors.As(err, &unsafe) {
		t.Fatalf("Clear through a symlink = %v, want an UnsafeDirError", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("a file behind the symlink was deleted: %v", err)
	}
	if _, err := Ensure(); !errors.As(err, &unsafe) {
		t.Errorf("Ensure on a symlink = %v, want an UnsafeDirError", err)
	}
	if _, err := LockQueue(0); !errors.As(err, &unsafe) {
		t.Errorf("LockQueue on a symlink = %v, want an UnsafeDirError", err)
	}
	if _, err := os.Stat(filepath.Join(target, "outbox", QueueLockName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lock file was made through the symlink: %v", err)
	}
}

// A real state folder whose outbox is a symlink: the writes and the clear
// would land behind it, so both are refused.
func TestASymlinkedOutboxUnderARealStateFolderIsRefused(t *testing.T) {
	freshState(t)
	if _, err := Ensure(); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "documents")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(target, "1-print-a.json")
	if err := os.WriteFile(keep, []byte(item(oldServer)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, OutboxDir()); err != nil {
		t.Fatal(err)
	}
	var unsafe *fsx.UnsafeDirError
	if _, err := LockQueue(0); !errors.As(err, &unsafe) {
		t.Fatalf("LockQueue = %v, want an UnsafeDirError", err)
	}
	held, err := fsx.TryLock(filepath.Join(t.TempDir(), ".put.lock"), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = held.Unlock() }()
	if _, err := Clear(held, ClearOptions{Owns: ownedBy(oldServer)}); !errors.As(err, &unsafe) {
		t.Fatalf("Clear = %v, want an UnsafeDirError", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("an item behind the symlink was deleted: %v", err)
	}
}
