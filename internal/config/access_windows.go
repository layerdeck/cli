//go:build windows

package config

import "os"

// writable: a file is opened for writing and closed at once, without
// truncating it, so the read-only attribute and an ACL that denies
// writing both fail here, as access(2) would say on POSIX; no probe file
// is made. A folder is taken as writable: a write that then fails for
// permission is a *ReadOnlyError from Save.
func writable(path string) error {
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}
