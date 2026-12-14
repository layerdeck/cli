// Package progress shows a long command's steps live in a terminal: a
// spinner while a step works, a bar while it downloads, then one settled
// line per step with the status screen's marks (style.Check), so the
// finished screen reads as a summary.
//
// Anything but a terminal that takes escape sequences gets no animation at
// all: a pipe, a file, a log, a test, NO_COLOR, TERM=dumb, CI, a --plain
// flag, or an old Windows console. There a Steps writes no carriage return
// and no escape sequence, and the command prints its own plain lines.
package progress

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"

	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
)

// Every is how often a live line is drawn again: 10 times a second.
const Every = 100 * time.Millisecond

// The escape sequences a live line uses.
const (
	clearLine  = "\r\x1b[2K"
	hideCursor = "\x1b[?25l"
	showCursor = "\x1b[?25h"
)

// frames are the spinner's, one per redraw.
var frames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Live is whether w takes the animation: a terminal with colour (so not
// NO_COLOR, TERM=dumb or an old Windows console, see style.For), outside
// CI, and plain not asked for.
func Live(s style.Style, getenv func(string) string, plain bool) bool {
	return out.Dressed(s, getenv, plain)
}

// Options are what a test fixes; the zero value is a real terminal's.
type Options struct {
	// Now is time.Now when nil.
	Now func() time.Time
	// Width is the terminal's columns, read again at each redraw so a
	// resize is followed; nil reads w's size, 80 when it cannot.
	Width func() int
	// Manual draws only when the test calls Tick: no timer runs.
	Manual bool
}

// Steps is the live display of one command's steps, one at a time. Its
// methods may be called from any goroutine. A Steps that is not live
// writes only what Done is given, without a mark.
type Steps struct {
	w     io.Writer
	st    style.Style
	live  bool
	now   func() time.Time
	width func() int

	mu      sync.Mutex
	text    string // the step under way; "" when none
	frame   int
	shown   bool // a live line is on the screen
	hidden  bool // the cursor is hidden
	bytes   bool // the step is a download
	done    int64
	total   int64 // -1 when not known
	started time.Time

	stop chan struct{}
	wg   sync.WaitGroup
}

// New is a Steps writing to w in style st, live when live is (see Live).
func New(w io.Writer, st style.Style, live bool, o Options) *Steps {
	s := &Steps{w: w, st: st, live: live, now: o.Now, width: o.Width}
	if s.now == nil {
		s.now = time.Now
	}
	if s.width == nil {
		s.width = func() int { return termWidth(w) }
	}
	if live && !o.Manual {
		s.stop = make(chan struct{})
		s.wg.Add(1)
		go s.run(s.stop)
	}
	return s
}

// IsLive is whether the steps are drawn live.
func (s *Steps) IsLive() bool { return s.live }

func (s *Steps) run(stop <-chan struct{}) {
	defer s.wg.Done()
	t := time.NewTicker(Every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.Tick()
		}
	}
}

// termWidth is w's columns, or 80.
func termWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if cols, _, err := term.GetSize(f.Fd()); err == nil && cols > 0 {
			return cols
		}
	}
	return 80
}

// Start begins a step: a spinner and text until Done.
func (s *Steps) Start(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text, s.bytes, s.done, s.total, s.started = text, false, 0, 0, s.now()
	s.draw()
}

// Text changes what the step under way says.
func (s *Steps) Text(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = text
	s.draw()
}

// Expect turns the step under way into a download of total bytes (-1 when
// not known), shown with a bar from the next redraw.
func (s *Steps) Expect(total int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.bytes, s.done, s.total, s.started = true, 0, total, s.now()
}

// Add counts n more bytes of the download; the next redraw shows them.
func (s *Steps) Add(n int64) {
	s.mu.Lock()
	s.done += n
	s.mu.Unlock()
}

// Write counts len(p) bytes, so a Steps can stand beside a download's file
// in an io.MultiWriter.
func (s *Steps) Write(p []byte) (int, error) {
	s.Add(int64(len(p)))
	return len(p), nil
}

// Counted is the bytes the step under way counted, and how long it has
// taken: for the line Done settles a download with.
func (s *Steps) Counted() (int64, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done, s.now().Sub(s.started)
}

// Tick draws the next frame. The timer calls it every Every; a test with
// Options.Manual calls it itself.
func (s *Steps) Tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.text == "" {
		return
	}
	s.frame++
	s.draw()
}

// draw puts the live line on the screen, cut to the terminal's width less
// one so it never wraps. s.mu is held.
func (s *Steps) draw() {
	if !s.live || s.text == "" {
		return
	}
	line := s.line(s.width())
	text := clearLine + line
	if !s.hidden {
		text = hideCursor + text
		s.hidden = true
	}
	_, _ = io.WriteString(s.w, text)
	s.shown = true
}

// line is the live line at width columns.
func (s *Steps) line(width int) string {
	room := max(width-1, 1)
	text := s.text
	var elapsed time.Duration
	if s.bytes {
		// The counts come before the text: a narrow terminal shortens
		// the text so they still show.
		elapsed = s.now().Sub(s.started)
		counts := ansi.StringWidth(Bar(s.done, s.total, elapsed, 0, s.st))
		if 2+ansi.StringWidth(text)+counts > room {
			text = ansi.Truncate(text, max(room-2-counts, 8), "…")
		}
	}
	head := s.st.Cyan(frames[s.frame%len(frames)]) + " " + text
	if s.bytes {
		head += Bar(s.done, s.total, elapsed, room-ansi.StringWidth(head), s.st)
	}
	return ansi.Truncate(head, room, "")
}

// Done settles the step under way: its live line is replaced by level's
// mark and text, on a line of its own that stays. Without a live display
// only the text is written.
func (s *Steps) Done(level style.Level, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = ""
	if !s.live {
		_, _ = fmt.Fprintln(s.w, text)
		return
	}
	s.erase()
	_, _ = fmt.Fprintf(s.w, "%s %s\n", s.st.Check(level), out.Highlight(s.st, text))
}

// Clear takes the live line off the screen, settling nothing: before the
// command writes a line of its own, to the same terminal or another.
func (s *Steps) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = ""
	s.erase()
}

// erase clears a live line on the screen. s.mu is held.
func (s *Steps) erase() {
	if s.shown {
		_, _ = io.WriteString(s.w, clearLine)
		s.shown = false
	}
}

// Close stops the redraws, clears a live line and shows the cursor again.
// It is safe to call more than once; a command defers it, so an error, a
// panic or Ctrl-C leaves the terminal clean.
func (s *Steps) Close() {
	s.mu.Lock()
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
	s.mu.Unlock()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text = ""
	s.erase()
	if s.hidden {
		_, _ = io.WriteString(s.w, showCursor)
		s.hidden = false
	}
}

// Bar is a download's progress in at most room columns, with a leading
// space: a bar, bytes done of total, percent, speed and time left. It
// drops the bar, then the speed and time, before it would not fit. With
// no total known it is the bytes and the speed.
func Bar(done, total int64, elapsed time.Duration, room int, st style.Style) string {
	rate := Rate(done, elapsed)
	speed, left := "", ""
	if rate > 0 {
		speed = Size(int64(rate)) + "/s"
		if total > 0 {
			left = style.Duration(Left(done, total, rate)) + " left"
		}
	}
	if total <= 0 {
		tail := ""
		if speed != "" {
			tail = "  " + speed
		}
		return fit(room, " "+Size(done), tail)
	}
	pct := Percent(done, total)
	counts := fmt.Sprintf(" %s of %s  %d%%", Size(done), Size(total), pct)
	tail := ""
	if speed != "" {
		tail = "  " + speed + "  " + left
	}
	// The bar: between 10 and 30 cells, only when room is left for it.
	cells := min(room-ansi.StringWidth(counts+tail)-3, 30)
	if cells < 10 {
		return fit(room, counts, tail)
	}
	fill := int(int64(cells) * min(done, total) / total)
	return " " + st.Green(strings.Repeat("█", fill)) + st.Dim(strings.Repeat("░", cells-fill)) + " " + counts[1:] + tail
}

// fit is head and tail when both fit in room, else head alone.
func fit(room int, head, tail string) string {
	if ansi.StringWidth(head+tail) <= room {
		return head + tail
	}
	return head
}

// Percent is done of total in whole percent, 0 to 100.
func Percent(done, total int64) int {
	if total <= 0 {
		return 0
	}
	return int(min(max(done, 0), total) * 100 / total)
}

// Rate is the bytes per second of done bytes in elapsed: 0 until half a
// second has gone, when a figure would only jump about.
func Rate(done int64, elapsed time.Duration) float64 {
	if elapsed < 500*time.Millisecond || done <= 0 {
		return 0
	}
	return float64(done) / elapsed.Seconds()
}

// Left is the time the rest of total takes at rate bytes a second,
// rounded up to a whole second.
func Left(done, total int64, rate float64) time.Duration {
	if rate <= 0 || done >= total {
		return 0
	}
	secs := float64(total-done) / rate
	return time.Duration(secs+0.999) * time.Second
}

// Size is n bytes as a person reads it: "812 B", "4.1 KB", "9.8 MB", in
// units of 1024 as update's size limit is.
func Size(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}
