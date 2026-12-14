// Package control is the local socket between the daemon and the TUI, the
// CLI and the slicer hook. JSON lines; the first message each way is a
// handshake with the protocol version and a run id, so an old client and a
// new daemon never misread each other. Nothing that crosses it holds a
// token or an access code: a secret shows only as a Presence.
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
	"regexp"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/telemetry"
)

const (
	ProtocolVersion = 1
	// PokeTimeout bounds the hook's whole poke: connect, handshake, answer.
	PokeTimeout = 200 * time.Millisecond
	// CallTimeout bounds a command's question to the daemon: its status,
	// or a reload.
	CallTimeout = 2 * time.Second
	// maxReply bounds one line a client reads: a status with every
	// printer fits well under it.
	maxReply = 1 << 20
	// PauseTimeout bounds printer.pause: the daemon answers once the
	// printer's watcher has stopped, which may take a few seconds.
	PauseTimeout = 8 * time.Second
	// MaxPause is the longest lease printer.pause takes: the longest
	// capture (1800 s) and 30 s more.
	MaxPause = 1830
)

var (
	ErrNoDaemon       = errors.New("no Layerdeck daemon is running")
	ErrAlreadyRunning = errors.New("another Layerdeck daemon already serves the control socket")
)

// FixedError is a Listen failure whose sentence already names its fix: a
// person sees it as it is, with nothing added. Listen's other errors are
// the system's own and name no fix.
type FixedError struct{ Err error }

func (e *FixedError) Error() string { return e.Err.Error() }
func (e *FixedError) Unwrap() error { return e.Err }

// withFix is a FixedError of fmt.Errorf(format, args...).
func withFix(format string, args ...any) error {
	return &FixedError{fmt.Errorf(format, args...)}
}

// Message is every message on the socket. Status is set only on the
// daemon's answer to status.get, and every field in it is plain text or a
// number (TestNoMessageCanCarryASecret). Serial and Seconds are
// printer.pause's (Seconds is the lease's length) and printer.resume's.
// Lease names one client's lease: printer.pause answers it, a renewal and
// printer.resume carry it. Logs is logs.get's: the daemon's log lines, which
// never hold a secret.
type Message struct {
	Type    string  `json:"type"`
	Version int     `json:"version,omitempty"`
	RunID   string  `json:"run_id,omitempty"`
	Error   string  `json:"error,omitempty"`
	Status  *Status `json:"status,omitempty"`
	Serial  string  `json:"serial,omitempty"`
	Seconds int     `json:"seconds,omitempty"`
	Lease   string  `json:"lease,omitempty"`
	// Logs is logs.get's: in a question, how many lines at most and the
	// number of the last line already seen; in the answer, the lines and
	// the number of the newest.
	Logs *Logs `json:"logs,omitempty"`
	// Restart is daemon.restart's answer.
	Restart *RestartInfo `json:"restart,omitempty"`
}

// Handler is what every daemon does: outbox.poke, send the outbox now.
type Handler interface {
	Poke()
}

// StatusHandler answers status.get. A Handler without it answers that it
// does not report its status.
type StatusHandler interface {
	Status() Status
}

// ReloadHandler answers config.reload: read the config again now, not at
// the next look.
type ReloadHandler interface {
	Reload()
}

// PauseHandler answers printer.pause and printer.resume: another command
// uses a printer, so the daemon stops following it for a while. Each client
// holds a lease of its own, and the printer stays paused while any lease is
// left. Pause takes a new lease when id is "", else renews lease id, and
// returns the lease's id once the printer's watcher has stopped; an error
// says the watcher did not stop in time (the lease is kept). Resume ends
// lease id only. A lease that is not renewed or resumed ends by itself.
type PauseHandler interface {
	Pause(serial string, lease time.Duration, id string) (string, error)
	Resume(serial, id string)
}

// serialShape is a printer serial the daemon follows.
var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// leaseShape is a lease id: NewRunID's 16 hex characters.
var leaseShape = regexp.MustCompile(`^[0-9a-f]{16}$`)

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
	owner   owner // the user served: a uid on Unix, an SID on Windows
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
			telemetry.Capture("control", r)
			logx.Warnf("a control connection handler panicked (%T); that connection was closed", r)
		}
	}()
	if err := s.checkPeer(conn); err != nil {
		logx.Warnf("%v", err)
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
		reply, after := s.reply(m)
		if send(conn, reply) != nil {
			return
		}
		if after != nil {
			delivered(conn, in)
			after()
			return
		}
	}
}

// answer is the reply to one message after the handshake.
func (s *Server) answer(m Message) Message {
	switch m.Type {
	case "outbox.poke":
		s.handler.Poke()
		return Message{Type: "ok"}
	case "status.get":
		h, ok := s.handler.(StatusHandler)
		if !ok {
			return Message{Type: "error", Error: "this daemon does not report its status"}
		}
		st := h.Status()
		return Message{Type: "status", Status: &st}
	case "config.reload":
		h, ok := s.handler.(ReloadHandler)
		if !ok {
			return Message{Type: "error", Error: "this daemon does not read its config again on request"}
		}
		h.Reload()
		return Message{Type: "ok"}
	case "printer.pause", "printer.resume":
		h, ok := s.handler.(PauseHandler)
		switch {
		case !ok:
			return Message{Type: "error", Error: "this daemon does not step aside for another command"}
		case !serialShape.MatchString(m.Serial):
			return Message{Type: "error", Error: "the serial must be 1 to 40 letters and digits"}
		case m.Lease != "" && !leaseShape.MatchString(m.Lease):
			return Message{Type: "error", Error: "the lease must be the one printer.pause answered"}
		case m.Type == "printer.resume":
			if m.Lease == "" {
				// A client from before leases: its pause ends by itself.
				return Message{Type: "error", Error: "printer.resume needs the lease printer.pause answered"}
			}
			h.Resume(m.Serial, m.Lease)
			return Message{Type: "ok"}
		case m.Seconds < 1 || m.Seconds > MaxPause:
			return Message{Type: "error", Error: fmt.Sprintf("the lease must be 1 to %d seconds", MaxPause)}
		}
		id, err := h.Pause(m.Serial, time.Duration(m.Seconds)*time.Second, m.Lease)
		if err != nil {
			return Message{Type: "error", Error: err.Error(), Lease: id}
		}
		return Message{Type: "ok", Lease: id}
	}
	if reply, ok := s.answerMore(m); ok {
		return reply
	}
	// Never repeat what the client sent: it could be anything.
	return Message{Type: "error", Error: "unknown message type"}
}

// Call asks a running daemon one thing within timeout: it connects,
// exchanges handshakes and, when m.Type is not "", sends m and returns
// the answer. With an empty m it returns the daemon's handshake (its run
// id). An error wrapping ErrNoDaemon means nothing listens; an answer of
// type "error" is returned with an error that quotes it.
func Call(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration, m Message) (Message, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, err := dialControl(ctx, dial, path)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = conn.Close() }()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	in := bufio.NewScanner(conn)
	in.Buffer(make([]byte, 0, 4096), maxReply)
	read := func() (Message, error) {
		if !in.Scan() {
			if err := in.Err(); err != nil {
				return Message{}, err
			}
			return Message{}, errors.New("the daemon closed the connection")
		}
		var reply Message
		err := json.Unmarshal(in.Bytes(), &reply)
		return reply, err
	}
	if err := send(conn, Message{Type: "handshake", Version: ProtocolVersion, RunID: NewRunID()}); err != nil {
		return Message{}, err
	}
	hello, err := read()
	if err != nil {
		return Message{}, err
	}
	if hello.Type != "handshake" || hello.Version != ProtocolVersion {
		return Message{}, fmt.Errorf("the daemon refused the handshake: %s", hello.Error)
	}
	if m.Type == "" {
		return hello, nil
	}
	if err := send(conn, m); err != nil {
		return Message{}, err
	}
	reply, err := read()
	if err != nil {
		return Message{}, err
	}
	if reply.Type == "error" {
		return reply, fmt.Errorf("the daemon refused %s: %s", m.Type, reply.Error)
	}
	return reply, nil
}

// Poke asks a running daemon to send the outbox now. Any error means the
// caller sends it itself: ErrNoDaemon when nothing listens, another error
// when the daemon did not answer in time or speaks another version.
func Poke(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) error {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "outbox.poke"})
	if err != nil {
		return err
	}
	if reply.Type != "ok" {
		return fmt.Errorf("the daemon did not take the poke: %s", reply.Error)
	}
	return nil
}

// Reload asks a running daemon to read the config again now.
func Reload(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) error {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "config.reload"})
	if err != nil {
		return err
	}
	if reply.Type != "ok" {
		return fmt.Errorf("the daemon did not take the reload: %s", reply.Error)
	}
	return nil
}

// Pause asks a running daemon to stop following printer serial for
// seconds (1 to MaxPause), and returns the lease once it has: lease "" takes
// a new one, else lease is renewed. An error wrapping ErrNoDaemon means no
// daemon runs, so nothing holds the printer. An error with a lease means
// the daemon took the lease but its watcher had not stopped in time: the
// caller still renews and resumes it.
func Pause(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration, serial string, seconds int, lease string) (string, error) {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "printer.pause", Serial: serial, Seconds: seconds, Lease: lease})
	if err != nil {
		return reply.Lease, err
	}
	if reply.Type != "ok" {
		return "", fmt.Errorf("the daemon did not take the pause: %s", reply.Error)
	}
	return reply.Lease, nil
}

// Resume asks a running daemon to end lease on printer serial. The daemon
// follows the printer again once no other lease is left.
func Resume(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration, serial, lease string) error {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "printer.resume", Serial: serial, Lease: lease})
	if err != nil {
		return err
	}
	if reply.Type != "ok" {
		return fmt.Errorf("the daemon did not take the resume: %s", reply.Error)
	}
	return nil
}

// GetStatus is a running daemon's status.
func GetStatus(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) (Status, error) {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "status.get"})
	if err != nil {
		return Status{}, err
	}
	if reply.Type != "status" || reply.Status == nil {
		return Status{}, errors.New("the daemon answered status.get without a status")
	}
	return *reply.Status, nil
}
