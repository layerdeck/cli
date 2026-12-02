//go:build unix

package control

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/netx"
)

func poke(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := dial(ctx, "unix", path)
	if err != nil {
		return fmt.Errorf("%w (%w)", ErrNoDaemon, err)
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	in := bufio.NewScanner(conn)
	in.Buffer(make([]byte, 0, 4096), 64*1024)
	read := func() (Message, error) {
		if !in.Scan() {
			if err := in.Err(); err != nil {
				return Message{}, err
			}
			return Message{}, errors.New("the daemon closed the connection")
		}
		var m Message
		err := json.Unmarshal(in.Bytes(), &m)
		return m, err
	}
	if err := send(conn, Message{Type: "handshake", Version: ProtocolVersion, RunID: NewRunID()}); err != nil {
		return err
	}
	reply, err := read()
	if err != nil {
		return err
	}
	if reply.Type != "handshake" || reply.Version != ProtocolVersion {
		return fmt.Errorf("the daemon refused the handshake: %s", reply.Error)
	}
	if err := send(conn, Message{Type: "outbox.poke"}); err != nil {
		return err
	}
	if reply, err = read(); err != nil {
		return err
	}
	if reply.Type != "ok" {
		return fmt.Errorf("the daemon did not take the poke: %s", reply.Error)
	}
	return nil
}

// removeFile is os.Remove, swapped by a test to make the removal fail: the
// folder is always made 0700 first, so a read-only folder cannot.
var removeFile = os.Remove

// Listen creates the socket at path in a private folder. A socket file
// nobody answers on is replaced; one a daemon answers on is
// ErrAlreadyRunning.
func Listen(path, runID string, h Handler) (*Server, error) {
	if len(path) > 100 {
		return nil, fmt.Errorf("the control socket path %s is longer than a Unix socket allows; set XDG_RUNTIME_DIR to a short folder", path)
	}
	if err := fsx.PrivateDir(filepath.Dir(path)); err != nil {
		return nil, err
	}
	switch fi, err := os.Lstat(path); {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("cannot look at the control socket path %s: %w; fix its folder's permissions and try again", path, err)
	case fi.Mode()&os.ModeSocket == 0:
		return nil, fmt.Errorf("%s exists and is not a socket, so Layerdeck will not remove it; move it away and try again", path)
	default:
		probe, cancel := context.WithTimeout(context.Background(), PokeTimeout)
		conn, err := netx.Dial()(probe, "unix", path)
		cancel()
		if err == nil {
			_ = conn.Close()
			return nil, ErrAlreadyRunning
		}
		// Only a refused connection proves nobody listens. A timeout, a
		// permission error or any other failure may be a live daemon.
		if !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("the control socket %s did not answer (%w) and may belong to a running daemon, so Layerdeck left it; stop that daemon or remove the file by hand", path, err)
		}
		if err := removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("cannot remove the stale control socket %s: %w; remove it by hand or fix the folder's permissions", path, err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return &Server{ln: ln, runID: runID, uid: os.Getuid(), handler: h, done: make(chan struct{})}, nil
}
