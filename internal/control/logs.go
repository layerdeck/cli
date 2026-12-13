package control

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

// MaxLogLines is the most lines logs.get gives: the daemon keeps 1000.
const MaxLogLines = 1000

// maxLogBytes bounds the lines of one answer as they are sent: JSON
// encoded, escapes and all. The rest of the answer is a few dozen bytes,
// so the whole stays well under maxReply, the most a client reads.
const maxLogBytes = maxReply / 2

// Logs is logs.get's question and answer.
type Logs struct {
	Count int      `json:"count,omitempty"` // the question: at most this many lines
	After int      `json:"after,omitempty"` // the question: only lines after this number
	Lines []string `json:"lines,omitempty"` // the answer, oldest first
	Last  int      `json:"last,omitempty"`  // the answer: the newest line's number
	// Run is the answer's: the daemon's run id. Line numbers start again
	// at 1 in a new run, so a client that sees another run starts over.
	Run string `json:"run,omitempty"`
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
	return Message{Type: "logs", Logs: &Logs{Lines: newestThatFit(lines, maxLogBytes), Last: last, Run: s.runID}}
}

// newestThatFit is the newest of lines whose JSON encoding, with a comma
// after each, takes at most budget bytes. A line that alone is over the
// budget is left out.
func newestThatFit(lines []string, budget int) []string {
	size, from := 0, len(lines)
	for from > 0 {
		encoded, err := json.Marshal(lines[from-1])
		if err != nil || size+len(encoded)+1 > budget {
			break
		}
		size += len(encoded) + 1
		from--
	}
	return lines[from:]
}

// GetLogs asks a running daemon for at most n of its recent log lines,
// after the line numbered after (0 for the start). The answer has them,
// oldest first, the newest line's number, to pass as after next time,
// and the daemon's run id: in another run, numbers start again.
func GetLogs(ctx context.Context, dial netx.DialFunc, path string, timeout time.Duration, n int, after int) (Logs, error) {
	reply, err := Call(ctx, dial, path, timeout, Message{Type: "logs.get", Logs: &Logs{Count: n, After: after}})
	if err != nil {
		return Logs{}, err
	}
	if reply.Type != "logs" || reply.Logs == nil {
		return Logs{}, errors.New("the daemon answered logs.get without its lines")
	}
	return *reply.Logs, nil
}
