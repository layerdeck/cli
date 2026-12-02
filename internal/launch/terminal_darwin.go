package launch

import "golang.org/x/sys/unix"

// isTerminal is isatty(3): tcgetattr succeeds only on a terminal.
func isTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), unix.TIOCGETA)
	return err == nil
}
