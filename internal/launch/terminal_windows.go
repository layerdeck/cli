package launch

import "golang.org/x/sys/windows"

// isTerminal: a console handle has a console mode; a file or pipe has none.
func isTerminal(fd uintptr) bool {
	var mode uint32
	return windows.GetConsoleMode(windows.Handle(fd), &mode) == nil
}
