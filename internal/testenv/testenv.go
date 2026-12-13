// Package testenv keeps tests away from the real user and the real network
// (testguard.py in the Layerdeck Python client scripts, version 1.6.12).
// Every package's TestMain calls Main, which, before any test runs:
//
//   - points every variable the client reads to find a home, a config, a
//     state folder, a runtime folder or a log at a fresh temp folder, and
//     unsets the proxy variables and the ones a slicer or a service sets;
//   - on Windows, gives the run a control pipe of its own ($LAYERDECK_PIPE);
//   - makes netx's default dialer refuse every connection that does not
//     stay on this machine (127.0.0.0/8, ::1, localhost, Unix sockets).
//
// A refused connection is printed at once and fails the run at the end,
// even when the code under test swallowed the error.
package testenv

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// Locations are pointed into the temp folder, relative to it.
var Locations = map[string]string{
	"HOME":            "home",
	"USERPROFILE":     "home",
	"XDG_CONFIG_HOME": "home/.config",
	"XDG_STATE_HOME":  "home/.local/state",
	"XDG_DATA_HOME":   "home/.local/share",
	"XDG_CACHE_HOME":  "home/.cache",
	"XDG_RUNTIME_DIR": "run",
	"APPDATA":         "home/AppData/Roaming",
	"LOCALAPPDATA":    "home/AppData/Local",
	"LAYERDECK_LOG":   "log/layerdeck_print.log",
}

// Cleared are unset: a developer's own settings, and what a slicer or a
// service manager would set.
var Cleared = []string{
	"LAYERDECK_CONFIG", "LAYERDECK_SERVICE", "LAYERDECK_ACCESS_CODE", "LAYERDECK_LINK_WAIT", "LAYERDECK_PIPE",
	"SLIC3R_PP_OUTPUT_NAME", "INVOCATION_ID", "XPC_SERVICE_NAME",
	"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy",
}

var (
	root      string
	blocked   atomic.Int32
	expecting atomic.Int32
)

// Root is the temp folder every location points into.
func Root() string { return root }

// BlockedError is a refused connection.
type BlockedError struct{ Address string }

func (e *BlockedError) Error() string {
	return fmt.Sprintf("testenv: blocked a connection to %s; tests may reach only this machine", e.Address)
}

// Expect runs fn while a refused connection is the expected outcome.
func Expect(fn func()) {
	expecting.Add(1)
	defer expecting.Add(-1)
	fn()
}

func refuse(address string) error {
	if expecting.Load() == 0 {
		blocked.Add(1)
		fmt.Fprintf(os.Stderr, "testenv: BLOCKED a connection to %s\n", address)
	}
	return &BlockedError{Address: address}
}

// Loopback dials only this machine.
func Loopback(ctx context.Context, network, address string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 5 * time.Second}
	if network == "unix" || network == "unixgram" || network == "unixpacket" {
		return d.DialContext(ctx, network, address)
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, refuse(address)
	}
	if host == "localhost" {
		return d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, refuse(address)
	}
	return d.DialContext(ctx, network, address)
}

// Main is the body of every TestMain.
func Main(m *testing.M) { os.Exit(run(m)) }

func run(m *testing.M) int {
	var err error
	// A short name: a Unix socket path must stay under 104 bytes on macOS.
	root, err = os.MkdirTemp("", "ldt")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testenv:", err)
		return 1
	}
	defer func() { _ = os.RemoveAll(root) }()
	for name, rel := range Locations {
		path := filepath.Join(root, filepath.FromSlash(rel))
		dir := path
		if name == "LAYERDECK_LOG" {
			dir = filepath.Dir(path)
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
		if err := os.Setenv(name, path); err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
	}
	for _, name := range Cleared {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
	}
	if runtime.GOOS == "windows" {
		// The control pipe's name is not a path, so no temp folder covers
		// it: this run gets a pipe of its own, and a test never reaches a
		// daemon the person runs.
		if err := os.Setenv("LAYERDECK_PIPE", `\\.\pipe\layerdeck-test-`+filepath.Base(root)); err != nil {
			fmt.Fprintln(os.Stderr, "testenv:", err)
			return 1
		}
	}
	restore := netx.SetDial(Loopback)
	defer restore()
	code := m.Run()
	if n := blocked.Load(); n > 0 {
		fmt.Fprintf(os.Stderr, "testenv: %d connection(s) to other machines were refused; see BLOCKED above\n", n)
		if code == 0 {
			code = 1
		}
	}
	return code
}
