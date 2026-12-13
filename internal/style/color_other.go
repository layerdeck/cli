//go:build !windows

package style

import "os"

// enableColor is true: every Unix terminal reads escape sequences.
func enableColor(*os.File) bool { return true }
