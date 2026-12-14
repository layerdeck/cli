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

	"github.com/layerdeck/cli/internal/hint"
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
		return "", withFix("cannot read this user's SID from the process token (%w), and the control pipe needs it to stay private to this user. Run Layerdeck again from this user's own sign-in session", err)
	}
	return u.User.Sid.String(), nil
})

// owner is the user a pipe serves.
type owner struct{ sid string }

// errForeignPipe is a control pipe held by another user's process. Pipe
// names are global to the computer, so another user can create
// \\.\pipe\layerdeck-<this user's SID> before this user's daemon does.
var errForeignPipe = errors.New("held by another user")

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

// dialControl opens the pipe and talks to it only when a process of this
// user serves it. The dial function is for sockets and is not used: a pipe
// on this computer never leaves it.
func dialControl(ctx context.Context, _ netx.DialFunc, path string) (net.Conn, error) {
	if !strings.HasPrefix(path, pipePrefix) {
		return nil, fmt.Errorf("%w (%s is not a pipe on this computer)", ErrNoDaemon, path)
	}
	want, err := ownSID()
	if err != nil {
		// Without the SID the pipe's name and its server cannot be told
		// apart from another user's: no daemon is trusted.
		return nil, fmt.Errorf("%w (%w)", ErrNoDaemon, err)
	}
	conn, err := winio.DialPipeContext(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("%w (%w)", ErrNoDaemon, err)
	}
	if err := checkServer(conn, path, want); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

// checkServer accepts a pipe only when its server process runs as want.
// The pipe's owner is not used: for an elevated creator it is
// BUILTIN\Administrators, not the user.
func checkServer(conn net.Conn, path, want string) error {
	h, err := pipeHandle(conn)
	if err != nil {
		return err
	}
	var pid uint32
	if err := windows.GetNamedPipeServerProcessId(h, &pid); err != nil {
		return withFix("cannot tell which process serves the control pipe %s (%w), so Layerdeck did not use it. Start this user's daemon again", path, err)
	}
	got, err := processSID(pid)
	if err != nil {
		return withFix("the control pipe %s may be %w: process %d, which serves it, did not show its user (%w), so Layerdeck did not use it. An administrator can end process %d so this user's daemon can serve the pipe", path, errForeignPipe, pid, err, pid)
	}
	if got != want {
		return withFix("the control pipe %s is %w: process %d runs as %s, not as this user (%s), so Layerdeck did not use it. An administrator can end process %d so this user's daemon can serve the pipe", path, errForeignPipe, pid, got, want, pid)
	}
	return nil
}

// pipeSDDL allows the user everything and everyone else nothing; P keeps
// inherited entries out.
func pipeSDDL(sid string) string { return "D:P(A;;GA;;;" + sid + ")" } //tui-text:allow a Windows security descriptor (SDDL)

// Listen creates the pipe at path, open only to this user. A pipe a
// daemon already serves is ErrAlreadyRunning.
func Listen(path, runID string, h Handler) (*Server, error) {
	if !strings.HasPrefix(path, pipePrefix) {
		return nil, withFix("%s is not a pipe on this computer. A control pipe's name starts with %s", path, pipePrefix)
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
			serr := checkServer(conn, path, sid)
			_ = conn.Close()
			if serr != nil {
				return nil, serr
			}
			return nil, ErrAlreadyRunning
		}
		return nil, withFix("cannot serve the control pipe %s (%w). It may belong to another daemon of this user, which %s shows, or to another user's process. Stop that daemon, or have an administrator end that process, and try again", path, err, hint.Command("status"))
	}
	return &Server{ln: ln, runID: runID, owner: owner{sid: sid}, handler: h, done: make(chan struct{})}, nil
}

// checkPeer accepts only a process of this user. The DACL already keeps
// others out; this is the second check, as SO_PEERCRED is on Linux.
func (s *Server) checkPeer(conn net.Conn) error {
	want := s.owner.sid
	got, err := clientSID(conn)
	if err != nil {
		return fmt.Errorf("refused a control connection from an unknown user (%w). Only this user may connect", err)
	}
	if got != want {
		return fmt.Errorf("refused a control connection from %s. Only this user (%s) may connect", got, want)
	}
	return nil
}

// clientSID is the user of the process at the other end of the pipe.
func clientSID(conn net.Conn) (string, error) {
	h, err := pipeHandle(conn)
	if err != nil {
		return "", err
	}
	var pid uint32
	if err := windows.GetNamedPipeClientProcessId(h, &pid); err != nil {
		return "", err
	}
	return processSID(pid)
}

// pipeHandle is a named pipe connection's handle.
func pipeHandle(conn net.Conn) (windows.Handle, error) {
	f, ok := conn.(interface{ Fd() uintptr })
	if !ok {
		return 0, errors.New("not a named pipe")
	}
	return windows.Handle(f.Fd()), nil
}

// processSID is the user a process runs as, from its token.
func processSID(pid uint32) (string, error) {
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
