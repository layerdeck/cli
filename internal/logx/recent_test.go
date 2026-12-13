package logx

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

func TestTheLastLinesAreKeptInMemory(t *testing.T) {
	t.Cleanup(SetOutput(io.Discard))
	KeepRecent(3)
	t.Cleanup(func() { KeepRecent(0) })
	if lines, last := Recent(10, 0); lines != nil || last != 0 {
		t.Errorf("before any line: %q %d", lines, last)
	}
	for i := 1; i <= 5; i++ {
		Infof("line %d", i)
	}
	lines, last := Recent(10, 0)
	if last != 5 || len(lines) != 3 {
		t.Fatalf("%q %d", lines, last)
	}
	for i, want := range []string{"INFO line 3", "INFO line 4", "INFO line 5"} {
		if !strings.HasSuffix(lines[i], want) {
			t.Errorf("line %d %q, want …%s", i, lines[i], want)
		}
	}
	if lines, _ := Recent(1, 0); len(lines) != 1 || !strings.HasSuffix(lines[0], "line 5") {
		t.Errorf("the last one: %q", lines)
	}
	// Following: only what came after the last number seen.
	Warnf("line 6")
	lines, last = Recent(10, 5)
	if last != 6 || len(lines) != 1 || !strings.HasSuffix(lines[0], "WARNING line 6") {
		t.Errorf("after 5: %q %d", lines, last)
	}
	if lines, last := Recent(10, 6); len(lines) != 0 || last != 6 {
		t.Errorf("nothing new: %q %d", lines, last)
	}
}

func TestTheRingHoldsAThousandLines(t *testing.T) {
	t.Cleanup(SetOutput(io.Discard))
	KeepRecent(1000)
	t.Cleanup(func() { KeepRecent(0) })
	for i := 1; i <= 1500; i++ {
		Infof("n%d", i)
	}
	lines, last := Recent(5000, 0)
	if last != 1500 || len(lines) != 1000 || !strings.HasSuffix(lines[0], " n501") || !strings.HasSuffix(lines[999], " n1500") {
		t.Errorf("%d lines up to %d: first %q last %q", len(lines), last, lines[0], lines[len(lines)-1])
	}
	var want []string
	for i := 1001; i <= 1500; i++ {
		want = append(want, fmt.Sprintf("n%d", i))
	}
	got, _ := Recent(5000, 1000)
	for i := range got {
		got[i] = got[i][strings.LastIndex(got[i], " ")+1:]
	}
	if !slices.Equal(got, want) {
		t.Errorf("after 1000: %d lines", len(got))
	}
}
