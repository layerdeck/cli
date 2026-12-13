//go:build windows

package fsx

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// PrivateDir creates dir and refuses one that is a symlink (a junction or
// a link) or not a folder. %LOCALAPPDATA% carries the user's own access
// rules; checking that no other account can read it is phase 3's Problem.
func PrivateDir(dir string) error {
	if err := makeParents(dir); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return CheckDir(dir)
}

// CheckDir refuses a folder that is a symlink or not a folder. A missing
// folder is fine. It changes nothing.
func CheckDir(dir string) error {
	st, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case st.Mode()&fs.ModeSymlink != 0 || st.Mode()&fs.ModeIrregular != 0:
		return &UnsafeDirError{Dir: dir, Reason: "is a link"}
	case !st.IsDir():
		return &UnsafeDirError{Dir: dir, Reason: "is not a folder"}
	}
	return nil
}

// ownDir accepts an existing folder, through a link too: on Windows the
// folders under the user's profile carry the user's own access rules.
func ownDir(dir string) error {
	st, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return &UnsafeDirError{Dir: dir, Reason: "is not a folder"}
	}
	return nil
}

// syncFolder is a no-op: Windows cannot open a folder for Sync from Go (the
// lesson bambu-timelapse's internal/layerdeck recorded). The file itself
// was synced before the rename.
func syncFolder(string) error { return nil }

// lockFile locks byte 0, the byte Python's msvcrt.locking takes, so the
// two lock each other out.
func lockFile(f *os.File) (bool, error) {
	ol := new(windows.Overlapped)
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func unlockFile(f *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, new(windows.Overlapped))
}

// heldOpen is a rename refused because another process holds the file
// open: without FILE_SHARE_DELETE that is ERROR_ACCESS_DENIED, and a
// sharing or lock violation otherwise. An ACL that denies writing gives
// ERROR_ACCESS_DENIED too; it is tried again, then reported as ErrInUse,
// and the caller tells the two apart by trying to open the file.
func heldOpen(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}
