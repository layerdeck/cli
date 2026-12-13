//go:build !unix

package service

import "os"

// writable: the file opens for writing (it is not truncated), so the
// read-only attribute and an ACL that denies writing both fail here.
func writable(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	return f.Close()
}
