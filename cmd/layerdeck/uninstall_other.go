//go:build !windows

package main

import "errors"

// spawnHidden runs the Windows final step, which only Windows has.
func spawnHidden(string) error {
	return errors.New("the last step runs on Windows only")
}
