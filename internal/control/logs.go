package control

import (
	"context"
	"errors"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// MaxLogLines is the most lines logs.get gives: the daemon keeps 1000.
const MaxLogLines = 1000

// maxLogBytes bounds the lines of one answer, well under maxReply.
const maxLogBytes = 512 << 10

// Logs is logs.get's question and answer.
type Logs struct {
	Count int      `json:"count,omitempty"` // the question: at most this many lines
	After int      `json:"after,omitempty"` // the question: only lines after this number
	Lines []string `json:"lines,omitempty"` // the answer, oldest first
	Last  int      `json:"last,omitempty"`  // the answer: the newest line's number
}

// LogsHandler answers logs.get with the daemon's recent log lines
// (logx.Recent).
type LogsHandler interface {
	Logs(n int, after int) ([]string, int)
}

func (s *Server) answerLogs(m Message) Message {
	h, ok := s.handler.(LogsHandler)
	if !ok {
		return Message{Type: "error", Error: "this daemon does not keep its log lines"}
	}
	q := Logs{Count: MaxLogLines}
	if m.Logs != nil {
		q = *m.Logs
	}
	if q.Count < 1 || q.Count > MaxLogLines {
		q.Count = MaxLogLines
	}
	lines, last := h.Logs(q.Count, q.After)
	// The newest lines that fit.
	size, from := 0, len(lines)
	for from > 0 && size+len(lines[from-1]) < maxLogBytes {
		size += len(lines[from-1]) + 1
		from--
	}
	return Message{Type: "logs", Logs: &Logs{Lines: lines[from:], Last: last}}
}

// GetLogs asks a running daemon for at most n of its recent log lines,
// after the line numbered after (0 for the start); it returns them, oldest
// first, and the newest line's number, to pass as after next time.
func GetLogs(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration, n int, after int) ([]string, int, error) {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "logs.get", Logs: &Logs{Count: n, After: after}})
	if err != nil {
		return nil, 0, err
	}
	if reply.Type != "logs" || reply.Logs == nil {
		return nil, 0, errors.New("the daemon answered logs.get without its lines")
	}
	return reply.Logs.Lines, reply.Logs.Last, nil
}
