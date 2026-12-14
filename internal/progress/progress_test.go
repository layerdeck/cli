package progress

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/progress/progresstest"
	"github.com/layerdeck/cli/internal/style"
)

// clock is a fake time that a test moves on.
type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)} }
func fixed(n int) func() int         { return func() int { return n } }
func live(buf *bytes.Buffer, c *clock, w int) *Steps {
	return New(buf, style.Terminal(false), true, Options{Now: c.now, Width: fixed(w), Manual: true})
}

func TestASpinnerAdvancesOneFramePerTick(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	s := live(&buf, c, 80)
	s.Start("Reading the release")
	s.Tick()
	s.Tick()
	want := hideCursor + clearLine + "⠋ Reading the release" + clearLine + "⠙ Reading the release" + clearLine + "⠹ Reading the release"
	if got := buf.String(); got != want {
		t.Errorf("frames\n got %q\nwant %q", got, want)
	}
}

func TestTheFinishedScreenIsTheSummary(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	s := live(&buf, c, 80)
	s.Start("Reading the release")
	s.Tick()
	s.Done(style.Good, "Found 2.0.0-alpha.4 on the pre-release channel")
	s.Start("Downloading layerdeck_linux_amd64")
	s.Expect(10 << 20)
	for range 30 {
		c.add(100 * time.Millisecond)
		s.Add(1 << 20 / 3)
		s.Tick()
	}
	s.Add(10<<20 - 30*(1<<20/3))
	n, took := s.Counted()
	if n != 10<<20 || took != 3*time.Second {
		t.Errorf("counted %d in %s", n, took)
	}
	s.Done(style.Good, "Downloaded 10.0 MB in 3s")
	s.Start("Restarting the background service")
	s.Done(style.Warn, "The daemon runs another binary")
	s.Close()
	lines, shown, _, unknown := progresstest.Screen(buf.String())
	want := []string{
		"✓ Found 2.0.0-alpha.4 on the pre-release channel",
		"✓ Downloaded 10.0 MB in 3s",
		"! The daemon runs another binary",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") || !shown || unknown != "" {
		t.Errorf("screen %q, cursor shown %v, unknown %q", lines, shown, unknown)
	}
}

func TestADownloadFrameHasTheBarCountsSpeedAndTimeLeft(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	s := live(&buf, c, 100)
	s.Start("Downloading layerdeck_linux_amd64")
	s.Expect(10 << 20)
	c.add(2 * time.Second)
	s.Add(4 << 20)
	buf.Reset()
	s.Tick()
	lines, _, _, _ := progresstest.Screen(buf.String())
	want := "⠙ Downloading layerdeck_linux_amd64 ███████░░░░░░░░░░░░ 4.0 MB of 10.0 MB  40%  2.0 MB/s  3s left"
	if len(lines) != 1 || lines[0] != want {
		t.Errorf("frame\n got %q\nwant %q", lines, want)
	}
}

// At 40 columns, and after a resize to 20, no frame reaches the last
// column, so none wraps.
func TestANarrowTerminalShortensTheLineAndNeverWraps(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	width := 40
	s := New(&buf, style.Terminal(true), true, Options{Now: c.now, Width: func() int { return width }, Manual: true})
	s.Start("Downloading layerdeck_windows_amd64.exe")
	s.Expect(12 << 20)
	for i := range 20 {
		c.add(200 * time.Millisecond)
		s.Add(1 << 19)
		if i == 10 {
			width = 20
		}
		s.Tick()
	}
	_, _, widest, unknown := progresstest.Screen(buf.String())
	if widest > 39 || unknown != "" {
		t.Errorf("widest line %d columns at 40 (unknown %q)", widest, unknown)
	}
	// The text gives way to the counts, not the other way round.
	if !strings.Contains(buf.String(), "Downloading l… 2.5 MB of 12.0 MB  20%") {
		t.Errorf("no counts at 40 columns: %q", buf.String())
	}
	buf.Reset()
	s.Tick()
	if _, _, widest, _ := progresstest.Screen(buf.String()); widest > 19 {
		t.Errorf("widest line %d columns at 20", widest)
	}
	s.Close()
}

func TestABarAt40ColumnsKeepsTheCountsAndDropsTheBar(t *testing.T) {
	got := Bar(4<<20, 10<<20, 2*time.Second, 20, style.Plain)
	if got != " 4.0 MB of 10.0 MB  40%" {
		t.Errorf("Bar = %q", got)
	}
	if got := Bar(4<<20, -1, 2*time.Second, 40, style.Plain); got != " 4.0 MB  2.0 MB/s" {
		t.Errorf("Bar with no total = %q", got)
	}
	if got := Bar(1<<20, 10<<20, 100*time.Millisecond, 60, style.Plain); strings.Contains(got, "/s") {
		t.Errorf("a speed before half a second: %q", got)
	}
}

func TestPlainStepsWriteNoCarriageReturnOrEscape(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	s := New(&buf, style.Plain, false, Options{Now: c.now, Width: fixed(80)})
	s.Start("Reading the release")
	s.Tick()
	s.Expect(100)
	s.Add(50)
	s.Text("Downloading")
	s.Tick()
	s.Done(style.Good, "Downloaded 100 B in 0s")
	s.Clear()
	s.Close()
	if got := buf.String(); got != "Downloaded 100 B in 0s\n" || strings.ContainsAny(got, "\r\x1b") {
		t.Errorf("plain wrote %q", got)
	}
}

// Ctrl-C ends the command, whose deferred Close takes the live line away
// and shows the cursor again.
func TestCloseMidStepLeavesTheTerminalClean(t *testing.T) {
	var buf bytes.Buffer
	c := newClock()
	s := live(&buf, c, 80)
	s.Start("Downloading layerdeck_linux_amd64")
	s.Expect(1 << 20)
	s.Add(1 << 19)
	c.add(time.Second)
	s.Tick()
	s.Close()
	s.Close() // twice is harmless
	raw := buf.String()
	if !strings.HasSuffix(raw, clearLine+showCursor) || strings.Count(raw, showCursor) != 1 {
		t.Errorf("close wrote %q", raw)
	}
	if lines, shown, _, _ := progresstest.Screen(raw); len(lines) != 0 || !shown {
		t.Errorf("left %q, cursor shown %v", lines, shown)
	}
}

// The timer draws at most 10 times a second.
func TestTheTimerRedrawsAtMostTenTimesASecond(t *testing.T) {
	var buf syncBuffer
	s := New(&buf, style.Terminal(false), true, Options{Width: fixed(80)})
	s.Start("Waiting")
	time.Sleep(550 * time.Millisecond)
	s.Close()
	if n := strings.Count(buf.String(), clearLine); n > 8 || n < 3 {
		t.Errorf("%d redraws in 550ms", n)
	}
}

func TestLiveNeedsAColourTerminalOutsideCIWithoutPlain(t *testing.T) {
	env := func(kv ...string) func(string) string {
		return func(k string) string {
			for i := 0; i < len(kv); i += 2 {
				if kv[i] == k {
					return kv[i+1]
				}
			}
			return ""
		}
	}
	cases := []struct {
		st     style.Style
		getenv func(string) string
		plain  bool
		want   bool
	}{
		{style.Terminal(true), env(), false, true},
		{style.Terminal(true), env("CI", "true"), false, false},
		{style.Terminal(true), env(), true, false},
		{style.Terminal(false), env(), false, false}, // NO_COLOR, TERM=dumb, an old console
		{style.Plain, env(), false, false},
	}
	for i, c := range cases {
		if got := Live(c.st, c.getenv, c.plain); got != c.want {
			t.Errorf("case %d: Live = %v", i, got)
		}
	}
}

func TestDownloadMaths(t *testing.T) {
	if p := Percent(5, 10); p != 50 {
		t.Errorf("Percent = %d", p)
	}
	if p := Percent(15, 10); p != 100 {
		t.Errorf("Percent over = %d", p)
	}
	if p := Percent(5, 0); p != 0 {
		t.Errorf("Percent of nothing = %d", p)
	}
	if r := Rate(4<<20, 2*time.Second); r != 2<<20 {
		t.Errorf("Rate = %v", r)
	}
	if r := Rate(4<<20, 400*time.Millisecond); r != 0 {
		t.Errorf("early Rate = %v", r)
	}
	if l := Left(4<<20, 10<<20, 2<<20); l != 3*time.Second {
		t.Errorf("Left = %s", l)
	}
	if l := Left(4<<20, 10<<20, 4<<20); l != 2*time.Second { // 1.5s rounds up
		t.Errorf("Left = %s", l)
	}
	for n, want := range map[int64]string{812: "812 B", 4198: "4.1 KB", 10276045: "9.8 MB", 3 << 30: "3.0 GB"} {
		if got := Size(n); got != want {
			t.Errorf("Size(%d) = %q, want %q", n, got, want)
		}
	}
}
