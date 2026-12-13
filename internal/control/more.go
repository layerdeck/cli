package control

import (
	"context"
	"fmt"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// RestartHandler answers daemon.restart: the binary was updated, so the
// daemon stops its parts and starts again with the new one.
type RestartHandler interface {
	Restart()
}

// answerMore is the reply to the messages of part 3b (daemon.restart,
// logs.get), and false for a type it does not know.
func (s *Server) answerMore(m Message) (Message, bool) {
	switch m.Type {
	case "logs.get":
		return s.answerLogs(m), true
	case "daemon.restart":
		h, ok := s.handler.(RestartHandler)
		if !ok {
			return Message{Type: "error", Error: "this daemon does not restart on request"}, true
		}
		h.Restart()
		return Message{Type: "ok"}, true
	}
	return Message{}, false
}

// Restart asks a running daemon to start again with the binary now in
// place. It answers before it stops. An error wrapping ErrNoDaemon means
// no daemon runs.
func Restart(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration) error {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "daemon.restart"})
	if err != nil {
		return err
	}
	if reply.Type != "ok" {
		return fmt.Errorf("the daemon did not take the restart: %s", reply.Error)
	}
	return nil
}
