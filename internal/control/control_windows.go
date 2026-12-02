//go:build windows

package control

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// The named pipe is deferred to phase 2: the daemon will serve
// \\.\pipe\layerdeck-<SID> with the DACL D:P(A;;GA;;;<SID>), through
// go-winio, and check each client's SID. Until then there is no daemon to
// poke, and the hook flushes itself. Phase 2 replaces this file only.
func poke(context.Context, netx.DialFunc, string, time.Duration) error { return ErrNoDaemon }

// Listen is not in phase 1 on Windows.
func Listen(string, string, Handler) (*Server, error) {
	return nil, errors.New("the Windows control pipe comes with the phase 2 daemon")
}

func peerUID(net.Conn) (int, error) { return -1, errors.New("no peer check on Windows until phase 2") }
