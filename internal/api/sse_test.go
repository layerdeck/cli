package api

import (
	"bytes"
	"reflect"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/logx"
)

func readAll(t *testing.T, stream string) []Event {
	t.Helper()
	var got []Event
	if err := ReadEvents(strings.NewReader(stream), false, func(e Event) bool { got = append(got, e); return true }); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestEventsCommentsAndData(t *testing.T) {
	stream := "event: hello\ndata: {\"client_id\": \"c1\"}\n\n: ping\n\n" +
		"event: test\r\ndata: {\"test_id\": \"t1\"}\r\n\r\n" +
		"data: line one\ndata:line two\n\n" +
		"id: 7\nevent: unfinished\ndata: lost at the end of the stream\n"
	want := []Event{
		{"hello", `{"client_id": "c1"}`},
		{"test", `{"test_id": "t1"}`},
		{"message", "line one\nline two"},
	}
	if got := readAll(t, stream); !reflect.DeepEqual(got, want) {
		t.Errorf("events %q\nwant   %q", got, want)
	}
}

func TestALineOver64KiBIsCutIntoLines(t *testing.T) {
	stream := "data: " + strings.Repeat("x", 70_000) + "\n\n"
	got := readAll(t, stream)
	if len(got) != 1 || len(got[0].Data) != 65536-len("data: ") {
		t.Fatalf("got %d events, first data %d bytes", len(got), len(got[0].Data))
	}
}

func TestReturningFalseStopsReading(t *testing.T) {
	n := 0
	_ = ReadEvents(strings.NewReader("data: a\n\ndata: b\n\n"), false, func(Event) bool { n++; return false })
	if n != 1 {
		t.Errorf("%d events read", n)
	}
}

func TestPingsAreEventsWhenAsked(t *testing.T) {
	var got []Event
	_ = ReadEvents(strings.NewReader(": ping\n\nevent: test\ndata: {}\n\n"), true, func(e Event) bool { got = append(got, e); return true })
	if want := []Event{{"ping", ""}, {"test", "{}"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("events %q", got)
	}
}

// A server that sends data lines and never a blank line must not grow the
// reader without limit: the event is dropped, the stream goes on.
func TestAnEventOverTheCapIsDroppedAndTheNextOneRead(t *testing.T) {
	var logs bytes.Buffer
	t.Cleanup(logx.SetOutput(&logs))
	line := "data: " + strings.Repeat("SECRETPAYLOAD", 1000) + "\n"
	var stream strings.Builder
	stream.WriteString("event: big\n")
	for stream.Len() < 3*MaxEventBytes {
		stream.WriteString(line)
	}
	stream.WriteString("\nevent: next\ndata: {}\n\n")
	got := readAll(t, stream.String())
	if want := []Event{{"next", "{}"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("%d events, want only the next one", len(got))
	}
	if n := strings.Count(logs.String(), "was dropped"); n != 1 || strings.Contains(logs.String(), "SECRETPAYLOAD") {
		t.Errorf("log %q: want one warning, no data", logs.String())
	}
}

func TestAnEventJustUnderTheCapIsDelivered(t *testing.T) {
	line := strings.Repeat("x", 60_000)
	var stream strings.Builder
	for i := 0; i < 15; i++ {
		stream.WriteString("data: " + line + "\n")
	}
	stream.WriteString("\n")
	if got := readAll(t, stream.String()); len(got) != 1 || len(got[0].Data) != 15*60_000+14 {
		t.Fatalf("got %d events", len(got))
	}
}
