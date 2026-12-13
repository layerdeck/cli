//go:build windows

package control

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"

	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/state"
)

// Until Task 2 of plan 2c-1 there is no pipe: no daemon can be asked, and
// the hook sends the outbox itself.

// Path is phase 1's: Task 2 makes it the named pipe.
func Path() string {
	if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "layerdeck", "control.sock")
	}
	return filepath.Join(state.Dir(), "control.sock")
}

func dialControl(context.Context, netx.DialFunc, string) (net.Conn, error) { return nil, ErrNoDaemon }

// Listen is not served on Windows until the named pipe.
func Listen(string, string, Handler) (*Server, error) {
	return nil, errors.New("the Windows control pipe comes with the phase 2 daemon")
}

func (s *Server) checkPeer(net.Conn) error {
	return errors.New("no peer check on Windows until the named pipe")
}
