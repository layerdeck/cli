//go:build windows

package control

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"

	"github.com/layerdeck/cli/internal/netx"
)

// pipePrefix starts every pipe on this computer. Any other name could
// reach another computer (\\server\pipe\x), which the control channel
// never does.
const pipePrefix = `\\.\pipe\`

// ownSID is this process's user, as an SID string (S-1-5-21-…).
var ownSID = sync.OnceValues(func() (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("cannot read this user's SID: %w", err)
	}
	return u.User.Sid.String(), nil
})

// Path is the named pipe \\.\pipe\layerdeck-<user SID>. $LAYERDECK_PIPE
// replaces it when it names a pipe on this computer: the tests set it
// (testenv), so they never reach a daemon the person runs.
func Path() string {
	if p := os.Getenv("LAYERDECK_PIPE"); strings.HasPrefix(p, pipePrefix) {
		return p
	}
	sid, err := ownSID()
	if err != nil {
		sid = "unknown"
	}
	return pipePrefix + "layerdeck-" + sid
}

// dialControl opens the pipe. The dial function is for sockets and is not
// used: a pipe on this computer never leaves it.
func dialControl(ctx context.Context, _ netx.DialFunc, path string) (net.Conn, error) {
	if !strings.HasPrefix(path, pipePrefix) {
		return nil, fmt.Errorf("%w (%s is not a pipe on this computer)", ErrNoDaemon, path)
	}
	conn, err := winio.DialPipeContext(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w (%w)", ErrNoDaemon, err)
	}
	return conn, nil
}

// pipeSDDL allows the user everything and everyone else nothing; P keeps
// inherited entries out.
func pipeSDDL(sid string) string { return "D:P(A;;GA;;;" + sid + ")" }

// Listen creates the pipe at path, open only to this user. A pipe a
// daemon already serves is ErrAlreadyRunning.
func Listen(path, runID string, h Handler) (*Server, error) {
	if !strings.HasPrefix(path, pipePrefix) {
		return nil, fmt.Errorf("%s is not a pipe on this computer; a control pipe's name starts with %s", path, pipePrefix)
	}
	sid, err := ownSID()
	if err != nil {
		return nil, err
	}
	ln, err := winio.ListenPipe(path, &winio.PipeConfig{SecurityDescriptor: pipeSDDL(sid)})
	if err != nil {
		probe, cancel := context.WithTimeout(context.Background(), PokeTimeout)
		conn, derr := winio.DialPipeContext(probe, path)
		cancel()
		if derr == nil {
			_ = conn.Close()
			return nil, ErrAlreadyRunning
		}
		return nil, fmt.Errorf("cannot serve the control pipe %s: %w", path, err)
	}
	return &Server{ln: ln, runID: runID, handler: h, done: make(chan struct{})}, nil
}

// checkPeer accepts only a process of this user. The DACL already keeps
// others out; this is the second check, as SO_PEERCRED is on Linux.
func (s *Server) checkPeer(conn net.Conn) error {
	want, err := ownSID()
	if err != nil {
		return err
	}
	got, err := clientSID(conn)
	if err != nil {
		return fmt.Errorf("refused a control connection from an unknown user (%w); only this user may connect", err)
	}
	if got != want {
		return fmt.Errorf("refused a control connection from %s; only this user (%s) may connect", got, want)
	}
	return nil
}

// clientSID is the user of the process at the other end of the pipe.
func clientSID(conn net.Conn) (string, error) {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return "", errors.New("not a named pipe")
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(windows.Handle(f.Fd()), &pid); err != nil {
		return "", err
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", err
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var token windows.Token
	if err := windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return "", err
	}
	defer func() { _ = token.Close() }()
	u, err := token.GetTokenUser()
	if err != nil {
		return "", err
	}
	return u.User.Sid.String(), nil
}
