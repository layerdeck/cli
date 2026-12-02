//go:build unix

package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPrivateFromTheOutset(t *testing.T) {
	old := syscall.Umask(0o022) // a write-then-chmod would leave a 0644 window
	t.Cleanup(func() { syscall.Umask(old) })
	dir := filepath.Join(t.TempDir(), "state")
	path := filepath.Join(dir, "x.json")
	if err := WriteAtomic(path, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("file mode %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("folder mode %v", st.Mode().Perm())
	}
}

func TestPrivateDirTightensAnOpenFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "open")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir); st.Mode().Perm() != 0o700 {
		t.Errorf("mode %v", st.Mode().Perm())
	}
}

func TestPrivateDirNeverChangesAParentItDidNotMake(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := PrivateDir(filepath.Join(shared, "a", "layerdeck")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(shared); st.Mode().Perm() != 0o755 {
		t.Errorf("the shared parent became %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(filepath.Join(shared, "a")); st.Mode().Perm() != 0o700 {
		t.Errorf("a parent it made is %v, want 0700", st.Mode().Perm())
	}
}

func TestPrivateDirRefusesASymlinkAndLeavesItsTargetAlone(t *testing.T) {
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "layerdeck")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	var unsafe *UnsafeDirError
	if err := PrivateDir(link); !errors.As(err, &unsafe) {
		t.Fatalf("PrivateDir(symlink) = %v, want an UnsafeDirError", err)
	}
	if err := WriteAtomic(filepath.Join(link, "x.json"), []byte("{}")); !errors.As(err, &unsafe) {
		t.Fatalf("WriteAtomic through a symlink = %v", err)
	}
	if st, _ := os.Stat(target); st.Mode().Perm() != 0o755 {
		t.Errorf("the target became %v", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(target, "x.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a file was written through the symlink: %v", err)
	}
}

func TestWriteAtomicSharedLeavesTheFolderModeAlone(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "etc")
	if err := os.Mkdir(shared, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(shared, "config.v2.json")
	if err := WriteAtomicShared(path, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(shared); st.Mode().Perm() != 0o755 {
		t.Errorf("the folder became %v", st.Mode().Perm())
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("the file is %v", st.Mode().Perm())
	}
}

// Python's outbox is not Layerdeck's: its lock leaves the folder's mode
// alone and follows a symlink to a folder this user owns, where TryLock
// would chmod the folder or refuse the link.
func TestAForeignLockLeavesTheFolderAsItIs(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "outbox")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o755); err != nil { // whatever the umask
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "outbox")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{folder, link} {
		l, err := LockForeign(filepath.Join(dir, ".lock"), 0)
		if err != nil {
			t.Fatalf("LockForeign in %s: %v", dir, err)
		}
		if _, err := LockForeign(filepath.Join(dir, ".lock"), 0); !errors.Is(err, ErrBusy) {
			t.Errorf("a second LockForeign in %s: %v, want ErrBusy", dir, err)
		}
		if err := l.Unlock(); err != nil {
			t.Fatal(err)
		}
	}
	if st, _ := os.Stat(folder); st.Mode().Perm() != 0o755 {
		t.Errorf("the folder became %v", st.Mode().Perm())
	}
	file := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var unsafe *UnsafeDirError
	if _, err := LockForeign(filepath.Join(file, ".lock"), 0); !errors.As(err, &unsafe) {
		t.Errorf("a lock under a file: %v, want an UnsafeDirError", err)
	}
	if _, err := LockForeign(filepath.Join(t.TempDir(), "missing", ".lock"), 0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a lock in a missing folder: %v, want ErrNotExist", err)
	}
}

// A symlink below the state root redirects writes as surely as one at the
// last folder: PrivateTree refuses it wherever it is.
func TestPrivateTreeRefusesASymlinkBelowTheRoot(t *testing.T) {
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "outbox")); err != nil {
		t.Fatal(err)
	}
	var unsafe *UnsafeDirError
	if err := PrivateTree(root, filepath.Join(root, "outbox", "rejected")); !errors.As(err, &unsafe) {
		t.Fatalf("a symlinked middle folder: %v, want an UnsafeDirError", err)
	}
	linkedRoot := filepath.Join(t.TempDir(), "state")
	if err := os.Symlink(root, linkedRoot); err != nil {
		t.Fatal(err)
	}
	if err := PrivateTree(linkedRoot, filepath.Join(linkedRoot, "x")); !errors.As(err, &unsafe) {
		t.Fatalf("a symlinked root: %v, want an UnsafeDirError", err)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("%d entries were made through the symlink", len(entries))
	}
	if st, _ := os.Stat(target); st.Mode().Perm() != 0o755 {
		t.Errorf("the target became %v", st.Mode().Perm())
	}
}

// A filesystem that cannot fsync a folder (EINVAL, ENOTSUP, ENOSYS) is not
// a failure: Python 1.6.12 ignores it, and taking back every outbox item on
// such a mount would stop the outbox working. EIO is a real failure.
func TestAFolderSyncTheFilesystemDoesNotSupportIsNotAFailure(t *testing.T) {
	old := folderSync
	t.Cleanup(func() { folderSync = old })
	for _, c := range []struct {
		errno   syscall.Errno
		durable bool
	}{
		{syscall.EINVAL, true}, {syscall.ENOTSUP, true}, {syscall.EOPNOTSUPP, true}, {syscall.ENOSYS, true},
		{syscall.EIO, false}, {syscall.EACCES, false},
	} {
		folderSync = func(*os.File) error { return &os.PathError{Op: "sync", Path: "d", Err: c.errno} }
		path := filepath.Join(t.TempDir(), "item.json")
		err := WriteAtomic(path, []byte("new"))
		if c.durable && err != nil {
			t.Errorf("%v: WriteAtomic = %v, want success", c.errno, err)
		}
		if !c.durable && !errors.Is(err, ErrNotDurable) {
			t.Errorf("%v: WriteAtomic = %v, want ErrNotDurable", c.errno, err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "new" {
			t.Errorf("%v: file %q, %v", c.errno, raw, err)
		}
	}
}
