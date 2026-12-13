//go:build unix

package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/netx"
)

// logger serves n lines that JSON escapes to six times their length.
type logger struct {
	counter
	n, width int
}

func (l *logger) Logs(int, int) ([]string, int) {
	lines := make([]string, l.n)
	for i := range lines {
		lines[i] = strings.Repeat(`<>&"\`+"\x01", l.width/6)
	}
	return lines, l.n
}

// A reply of lines full of characters JSON escapes still fits what the
// client reads, with the newest lines kept, and names the daemon's run.
func TestALogsReplyFitsTheClientsLimitEncoded(t *testing.T) {
	serveHandler(t, &logger{n: MaxLogLines, width: 1200})
	got, err := GetLogs(context.Background(), netx.Dial(), Path(), CallTimeout, MaxLogLines, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Lines) == 0 || got.Last != MaxLogLines || got.Run != "daemon-run" {
		t.Fatalf("%d lines up to %d, run %q", len(got.Lines), got.Last, got.Run)
	}
	raw, err := json.Marshal(Message{Type: "logs", Logs: &got})
	if err != nil || len(raw) >= maxReply {
		t.Errorf("reply of %d bytes, the client reads at most %d", len(raw), maxReply)
	}
}

func TestNewestThatFitCountsTheEncodedSize(t *testing.T) {
	lines := []string{"old", `"""`, "<"}
	// "<" goes as "\u003c" with its quotes: 8 bytes and a comma; `"""`
	// goes as "\"\"\"": 8 and a comma.
	if got := newestThatFit(lines, 18); len(got) != 2 || got[0] != `"""` {
		t.Errorf("%q", got)
	}
	if got := newestThatFit(lines, 8); len(got) != 0 {
		t.Errorf("%q fit in 8 bytes", got)
	}
}
