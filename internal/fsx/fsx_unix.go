//go:build unix

package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// PrivateDir makes dir, one of Layerdeck's own folders, private: created
// 0700 in one step (Mkdir, never a looser folder chmodded later), its
// missing parents 0700 and its existing parents untouched. An existing dir
// is checked without following a symlink (CheckDir), and a looser mode is
// tightened to 0700: the folder is Layerdeck's.
func PrivateDir(dir string) error {
	if err := makeParents(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := CheckDir(dir); err != nil {
		return err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if st.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// CheckDir refuses a folder Layerdeck would clear or write in that is a
// symlink, not a folder, or another user's. A missing folder is fine. It
// changes nothing.
func CheckDir(dir string) error {
	st, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case st.Mode()&fs.ModeSymlink != 0:
		return &UnsafeDirError{Dir: dir, Reason: "is a symbolic link"}
	case !st.IsDir():
		return &UnsafeDirError{Dir: dir, Reason: "is not a folder"}
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return &UnsafeDirError{Dir: dir, Reason: fmt.Sprintf("belongs to another user (uid %d)", sys.Uid)}
	}
	return nil
}

// ownDir accepts a folder that is not Layerdeck's but this user's: Stat
// follows a symlink, and what it points at must be a folder this user
// owns. Its mode is not looked at and never changed.
func ownDir(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return &UnsafeDirError{Dir: dir, Reason: "is not a folder"}
	}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && int(sys.Uid) != os.Getuid() {
		return &UnsafeDirError{Dir: dir, Reason: fmt.Sprintf("belongs to another user (uid %d)", sys.Uid)}
	}
	return nil
}

// folderSync is the fsync of an open folder, swapped by a test to inject
// an errno.
var folderSync = func(d *os.File) error { return d.Sync() }

// syncFolder fsyncs dir. A filesystem that cannot sync a folder (EINVAL,
// ENOTSUP, EOPNOTSUPP, ENOSYS: some network and FUSE mounts) is no failure,
// as in Python 1.6.12; any other error, EIO included, is one.
func syncFolder(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = folderSync(d)
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTSUP) ||
		errors.Is(err, syscall.EOPNOTSUPP) || errors.Is(err, syscall.ENOSYS) {
		err = nil
	}
	return errors.Join(err, d.Close())
}

func lockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }

// heldOpen is false: POSIX replaces a file another process holds open.
func heldOpen(error) bool { return false }
