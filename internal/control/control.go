// Package control is the local socket between the daemon and the TUI, the
// CLI and the slicer hook. JSON lines; the first message each way is a
// handshake with the protocol version and a run id, so an old client and a
// new daemon never misread each other. Nothing that crosses it holds a
// token or an access code. In phase 1 only tests run the server side.
package control

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/state"
)

const (
	ProtocolVersion = 1
	// PokeTimeout bounds the hook's whole poke: connect, handshake, answer.
	PokeTimeout = 200 * time.Millisecond
)

var (
	ErrNoDaemon       = errors.New("no Layerdeck daemon is running")
	ErrAlreadyRunning = errors.New("another Layerdeck daemon already serves the control socket")
)

// Message is every message on the socket. Only plain fields: a secret
// cannot ride along.
type Message struct {
	Type    string `json:"type"`
	Version int    `json:"version,omitempty"`
	RunID   string `json:"run_id,omitempty"`
	Error   string `json:"error,omitempty"`
}

// Handler is what the daemon does for a message.
type Handler interface {
	Poke() // outbox.poke: send the outbox now
}

// Path is $XDG_RUNTIME_DIR/layerdeck/control.sock, else the state
// folder's control.sock.
func Path() string {
	if x := os.Getenv("XDG_RUNTIME_DIR"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "layerdeck", "control.sock")
	}
	return filepath.Join(state.Dir(), "control.sock")
}

// NewRunID is 16 random hex characters naming one process's run.
func NewRunID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Server serves the socket.
type Server struct {
	ln      net.Listener
	runID   string
	uid     int
	handler Handler
	mu      sync.Mutex
	closed  bool
	done    chan struct{} // closed by Close, ends Serve's watcher
}

// Serve accepts connections until ctx ends or Close is called.
func (s *Server) Serve(ctx context.Context) error {
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-s.done:
		}
	}()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		go s.handle(conn)
	}
}

// Close stops serving and removes the socket.
func (s *Server) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	close(s.done)
	return s.ln.Close()
}

func send(conn net.Conn, m Message) error { return json.NewEncoder(conn).Encode(m) }

func (s *Server) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	defer func() {
		// A handler that panics must not take the daemon down. The value is
		// not logged: it could hold part of a message.
		if r := recover(); r != nil {
			logx.Warnf("a control connection handler panicked (%T); that connection was closed", r)
		}
	}()
	uid, err := peerUID(conn)
	if err != nil {
		logx.Warnf("refused a control connection from an unknown user (%v); only this user (%d) may connect", err, s.uid)
		return
	}
	if uid != s.uid {
		logx.Warnf("refused a control connection from user %d; only this user (%d) may connect", uid, s.uid)
		return
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	in := bufio.NewScanner(conn)
	in.Buffer(make([]byte, 0, 4096), 64*1024)
	if !in.Scan() {
		return
	}
	var hello Message
	if err := json.Unmarshal(in.Bytes(), &hello); err != nil || hello.Type != "handshake" {
		_ = send(conn, Message{Type: "error", Error: "the first message must be a handshake"})
		return
	}
	if hello.Version != ProtocolVersion {
		_ = send(conn, Message{Type: "error", Error: fmt.Sprintf(
			"this daemon speaks control protocol %d and the client speaks %d; run the same layerdeck version for both", ProtocolVersion, hello.Version)})
		return
	}
	if send(conn, Message{Type: "handshake", Version: ProtocolVersion, RunID: s.runID}) != nil {
		return
	}
	for in.Scan() {
		var m Message
		if err := json.Unmarshal(in.Bytes(), &m); err != nil {
			_ = send(conn, Message{Type: "error", Error: "not a JSON message"})
			return
		}
		switch m.Type {
		case "outbox.poke":
			s.handler.Poke()
			_ = send(conn, Message{Type: "ok"})
		default: // never repeat what the client sent: it could be anything
			_ = send(conn, Message{Type: "error", Error: "unknown message type"})
		}
	}
}

// Poke asks a running daemon to send the outbox now. Any error means the
// caller sends it itself: ErrNoDaemon when nothing listens, another error
// when the daemon did not answer in time or speaks another version.
func Poke(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) error {
	return poke(ctx, dial, path, timeout)
}
