//go:build unix

package service

import "golang.org/x/sys/unix"

// writable is access(2) with W_OK, as os.access in managed_outside.
func writable(path string) error { return unix.Access(path, unix.W_OK) }
