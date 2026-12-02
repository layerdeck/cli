package api

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"unicode"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// Event is one server-sent event.
type Event struct{ Name, Data string }

const maxLine = 1 << 16

// MaxEventBytes bounds one event's name and data together. A line is at
// most 64 KiB, but a server that sends data lines and never a blank line
// would otherwise grow the event without limit.
const MaxEventBytes = 1 << 20

// ReadEvents calls fn for every event in a text/event-stream, as iter_sse
// does: comments (the server's pings) are skipped, or come as an event
// named "ping" with pings true; data lines are joined
// with "\n", an event without a name is "message", a line is at most
// 64 KiB (a longer one is cut into lines), and an event the stream ends
// in the middle of is dropped. An event whose name and data pass
// MaxEventBytes is dropped too, with one warning (never its data); the
// reader goes on at the next blank line. fn returns false to stop.
func ReadEvents(r io.Reader, pings bool, fn func(Event) bool) error {
	br := bufio.NewReaderSize(r, maxLine)
	name := ""
	var data []string
	size, tooBig := 0, false
	for {
		raw, err := br.ReadSlice('\n')
		if len(raw) > 0 {
			line := strings.TrimRight(pyfmt.Decode(raw), "\r\n")
			switch {
			case line == "":
				if !tooBig && (name != "" || len(data) > 0) {
					ev := Event{Name: name, Data: strings.Join(data, "\n")}
					if ev.Name == "" {
						ev.Name = "message"
					}
					if !fn(ev) {
						return nil
					}
				}
				name, data, size, tooBig = "", nil, 0, false
			case strings.HasPrefix(line, ":"):
				if pings && !fn(Event{Name: "ping"}) {
					return nil
				}
			case tooBig:
				// the rest of an event that passed the cap: ignored
			case strings.HasPrefix(line, "event:"):
				size -= len(name)
				name = pyfmt.Strip(line[len("event:"):])
				size += len(name)
			case strings.HasPrefix(line, "data:"):
				text := strings.TrimLeftFunc(line[len("data:"):], unicode.IsSpace)
				size += len(text) + 1
				data = append(data, text)
			}
			if size > MaxEventBytes && !tooBig {
				tooBig, name, data = true, "", nil
				logx.Warnf("an event passed %d bytes and was dropped", MaxEventBytes)
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return err
		}
	}
}
