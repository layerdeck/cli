//go:build windows

package style

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableColor turns on the console's escape sequences (Windows 10 and up,
// and every Windows Terminal); an older console keeps the text uncoloured.
func enableColor(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
