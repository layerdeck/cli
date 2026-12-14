// Package fsx holds the file rules every private file follows: a 0700
// folder, a 0600 file written atomically (_write_private in
// layerdeck_print.py), and an exclusive lock shared between processes
// (outbox_lock).
package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ErrBusy: another process (or this one) holds the lock.
var ErrBusy = errors.New("held by another Layerdeck process")

// ErrNotDurable: the file was renamed into place, but its folder could not
// be synced, so the rename may not survive a crash. The new file is
// visible; a caller that must not publish an unsynced file (the outbox)
// takes it back.
var ErrNotDurable = errors.New("the folder could not be synced, so the new file may not survive a crash")

// syncDir makes a rename in dir durable: syncFolder, swapped by a test to
// inject a failure.
var syncDir = syncFolder

// ErrInUse: a file could not be replaced, after a few tries over about a
// second, because another program holds it open (Windows refuses a rename
// over such a file with a sharing or an access error). It is not a file
// that may not be written.
var ErrInUse = errors.New("another program may hold it open")

// The rename that replaces a file, how to tell a refusal that passes, and
// how often and how long to try again: 5 tries, 50 ms apart and doubling,
// about 750 ms in all. Tests swap them.
var (
	renameFile  = os.Rename
	renameInUse = heldOpen
	renameTries = 5
	renameWait  = 50 * time.Millisecond
)

// replace renames from over to, again while another program holds to open.
func replace(from, to string) error {
	wait := renameWait
	for try := 1; ; try++ {
		err := renameFile(from, to)
		if err == nil || !renameInUse(err) {
			return err
		}
		if try >= renameTries {
			return fmt.Errorf("%w: %w", err, ErrInUse)
		}
		time.Sleep(wait)
		wait *= 2
	}
}

// UnsafeDirError: a folder Layerdeck would write in is a symlink, not a
// folder, or another user's. Nothing is written in it or deleted from it.
type UnsafeDirError struct{ Dir, Reason string }

func (e *UnsafeDirError) Error() string {
	return fmt.Sprintf("the folder %s %s. Layerdeck keeps private files there, so remove it or fix it and try again", e.Dir, e.Reason)
}

// makeParents creates the missing folders above dir, 0700, and never
// changes one that exists: it may be shared, such as /etc or ~/secrets.
func makeParents(dir string) error {
	return os.MkdirAll(filepath.Dir(dir), 0o700)
}

// PrivateTree is PrivateDir on root and on every folder from root down to
// dir, which must be root or inside it. Each one is made 0700 or checked
// without following a symlink, so a link anywhere under the state root
// (the outbox, rejected/) is refused, not only one at the last folder.
func PrivateTree(root, dir string) error {
	root, dir = filepath.Clean(root), filepath.Clean(dir)
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return &UnsafeDirError{Dir: dir, Reason: "is not inside the state folder " + root}
	}
	if err := PrivateDir(root); err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	p := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		p = filepath.Join(p, part)
		if err := PrivateDir(p); err != nil {
			return err
		}
	}
	return nil
}

// WriteAtomic writes data to path in one of Layerdeck's own folders, made
// private first (PrivateDir). See writeAtomic.
func WriteAtomic(path string, data []byte) error {
	if err := PrivateDir(filepath.Dir(path)); err != nil {
		return err
	}
	return writeAtomic(path, data)
}

// WriteAtomicShared writes data to path in a folder that is not
// Layerdeck's own (a --config file's folder, a token_file's): missing
// folders are created 0700, an existing one is left as it is.
func WriteAtomicShared(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := makeParents(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return writeAtomic(path, data)
}

// writeAtomic writes data to path through a fresh 0600 temp file in the
// same folder, flushed to disk and renamed over path: never a predictable
// name a planted symlink could stand in for, never briefly readable by
// others, never half written. A rename refused while another program holds
// path open is tried again for a moment, then wraps ErrInUse. Then the
// rename itself is made durable by syncing the folder (POSIX only). When
// that sync fails, the file is already in place and the error wraps
// ErrNotDurable.
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil && !errors.Is(err, errors.ErrUnsupported) {
		return fail(err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := replace(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := syncDir(dir); err != nil {
		return fmt.Errorf("%w (%s: %w)", ErrNotDurable, dir, err)
	}
	return nil
}

// Lock is an exclusive lock on a file.
type Lock struct{ f *os.File }

// TryLock takes the lock on path (created if missing) in one of
// Layerdeck's own folders, made private first (PrivateDir), waiting up to
// wait for another holder to let go. It returns ErrBusy when the wait runs
// out. Closing the file, or the process dying, releases it.
func TryLock(path string, wait time.Duration) (*Lock, error) {
	if err := PrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return lockPath(path, wait)
}

// LockForeign takes the lock on path in a folder that is not Layerdeck's:
// the Python outbox's .lock, the lock Python's outbox_lock takes. The
// folder must exist; it is never created, never made private and never
// refused for its mode. A symlink to it is followed only when what it
// points at is a folder this user owns (ownDir).
func LockForeign(path string, wait time.Duration) (*Lock, error) {
	if err := ownDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return lockPath(path, wait)
}

func lockPath(path string, wait time.Duration) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		ok, err := lockFile(f)
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
		if ok {
			return &Lock{f: f}, nil
		}
		if !time.Now().Before(deadline) {
			if err := f.Close(); err != nil {
				return nil, errors.Join(ErrBusy, err)
			}
			return nil, ErrBusy
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Unlock releases the lock.
func (l *Lock) Unlock() error {
	if l == nil || l.f == nil {
		return nil
	}
	unlockFile(l.f)
	err := l.f.Close()
	l.f = nil
	return err
}
