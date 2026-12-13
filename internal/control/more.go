package control

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// RestartInfo is daemon.restart's answer: the binary the daemon runs and
// its version, and whether it restarts at once (Now) or first waits for
// quiet (no job event in memory, no flush under way), at most WaitSeconds,
// and then restarts anyway.
type RestartInfo struct {
	Executable  string `json:"executable,omitempty"`
	Version     string `json:"version,omitempty"`
	Now         bool   `json:"now"`
	WaitSeconds int    `json:"wait_seconds,omitempty"`
}

// RestartHandler answers daemon.restart: the binary was updated, so the
// daemon stops its parts and starts again with the new one. Restart says
// how; start begins the restart, and is called only once the answer has
// reached the client.
type RestartHandler interface {
	Restart() (info RestartInfo, start func())
}

// deliverWait bounds how long the server waits for a client to read an
// answer that comes before the daemon stops.
const deliverWait = 2 * time.Second

// reply is the reply to one message after the handshake, and what to do
// once the client has it (nil for nothing).
func (s *Server) reply(m Message) (Message, func()) {
	if m.Type != "daemon.restart" {
		return s.answer(m), nil
	}
	h, ok := s.handler.(RestartHandler)
	if !ok {
		return Message{Type: "error", Error: "this daemon does not restart on request"}, nil
	}
	info, start := h.Restart()
	return Message{Type: "ok", Restart: &info}, start
}

// delivered waits, within deliverWait, until the client has read what was
// sent: a named pipe is flushed, and the client closes the connection once
// it has its answer.
func delivered(conn net.Conn, in *bufio.Scanner) {
	if f, ok := conn.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
	_ = conn.SetReadDeadline(time.Now().Add(deliverWait))
	for in.Scan() {
	}
}

// answerMore is the reply to logs.get, and false for a type it does not
// know.
func (s *Server) answerMore(m Message) (Message, bool) {
	if m.Type == "logs.get" {
		return s.answerLogs(m), true
	}
	return Message{}, false
}

// Restart asks a running daemon to start again with the binary now in
// place, and returns its answer, which it sends before it stops. An error
// wrapping ErrNoDaemon means no daemon runs.
func Restart(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) (RestartInfo, error) {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "daemon.restart"})
	if err != nil {
		return RestartInfo{}, err
	}
	if reply.Type != "ok" {
		return RestartInfo{}, fmt.Errorf("the daemon did not take the restart: %s", reply.Error)
	}
	if reply.Restart == nil {
		return RestartInfo{Now: true}, nil // a daemon that restarts at once and says nothing more
	}
	return *reply.Restart, nil
}
