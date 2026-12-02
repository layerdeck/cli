//go:build !linux && !darwin && !windows

package launch

// isTerminal: the release builds only Linux, macOS and Windows. Elsewhere
// nothing counts as a terminal, so the runner is "background".
func isTerminal(uintptr) bool { return false }
