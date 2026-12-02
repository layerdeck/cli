//go:build unix

package config

import "golang.org/x/sys/unix"

// writable is access(2) with W_OK: the kernel says whether this user may
// write path, and no probe file is made in the folder on every load.
func writable(path string) error { return unix.Access(path, unix.W_OK) }
