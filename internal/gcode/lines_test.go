package gcode

import (
	"reflect"
	"strings"
	"testing"
)

func collectLines(t *testing.T, text string, stopAfter int) []string {
	t.Helper()
	var got []string
	err := eachLine(strings.NewReader(text), func(line []byte) bool {
		got = append(got, string(line))
		return stopAfter == 0 || len(got) < stopAfter
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestEachLineKeepsTheNewlineAndTheUnterminatedLastLine(t *testing.T) {
	got := collectLines(t, "a\n\nb\r\nlast", 0)
	want := []string{"a\n", "\n", "b\r\n", "last"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lines = %q, want %q", got, want)
	}
	if got := collectLines(t, "", 0); len(got) != 0 {
		t.Errorf("empty input gave %q", got)
	}
}

func TestEachLineHasNoLineLengthLimit(t *testing.T) {
	long := strings.Repeat("x", 3*64*1024+5) + "\n"
	got := collectLines(t, "short\n"+long+"tail\n", 0)
	want := []string{"short\n", long, "tail\n"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %d lines, first lengths %d %d", len(got), len(got[0]), len(got[1]))
	}
}

func TestEachLineStopsWhenTheCallbackSaysSo(t *testing.T) {
	if got := collectLines(t, "1\n2\n3\n", 2); !reflect.DeepEqual(got, []string{"1\n", "2\n"}) {
		t.Errorf("lines = %q", got)
	}
}
