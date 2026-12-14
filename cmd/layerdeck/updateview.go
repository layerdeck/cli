package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/progress"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
)

// updateView is what update shows as it goes. In a terminal (progress.Live)
// each step is a live line that settles into a marked one; anywhere else
// (a pipe, a file, a test, NO_COLOR, TERM=dumb, CI, --plain) update prints
// its plain lines, the same as before there was a live view, with no
// carriage return and no escape sequence.
type updateView struct {
	steps          *progress.Steps
	live           bool
	stdout, stderr io.Writer
	// out and errOut write the result lines: marked and coloured when the
	// view is live, plain otherwise.
	out, errOut *out.Out

	// The downloads so far, for the line that settles them: bytes of the
	// files already done, and when the first one started.
	fetched   int64
	fetchFrom time.Time
	fetching  bool
}

// updateProgress makes the steps of a live view; a test replaces it to fix
// the width and the time.
var updateProgress = func(w io.Writer, st style.Style) *progress.Steps {
	return progress.New(w, st, true, progress.Options{})
}

// newUpdateView is the view for stdout: live when it is a terminal that
// takes it and plain is not asked for.
func newUpdateView(stdout, stderr io.Writer, getenv func(string) string, plain bool) *updateView {
	st := style.For(stdout, getenv)
	v := &updateView{stdout: stdout, stderr: stderr, out: out.Plain(stdout), errOut: out.Plain(stderr)}
	if progress.Live(st, getenv, plain) {
		v.live, v.steps = true, updateProgress(stdout, st)
		v.out, v.errOut = out.New(stdout, getenv, plain), out.New(stderr, getenv, plain)
	}
	return v
}

// close leaves the terminal clean: no live line, the cursor shown.
func (v *updateView) close() {
	if v.live {
		v.steps.Close()
	}
}

// start shows a live step; plain shows nothing.
func (v *updateView) start(text string) {
	if v.live {
		v.steps.Start(text)
	}
}

// text changes what the live step says.
func (v *updateView) text(text string) {
	if v.live {
		v.steps.Text(text)
	}
}

// clear takes the live line away before plain lines are printed.
func (v *updateView) clear() {
	if v.live {
		v.steps.Clear()
	}
}

// say settles a step: live, liveText with level's mark; plain, plainText
// as its own line on stdout ("" for none).
func (v *updateView) say(level style.Level, liveText, plainText string) {
	switch {
	case v.live:
		v.steps.Done(level, liveText)
	case plainText != "":
		fmt.Fprintln(v.stdout, plainText)
	}
}

// fail ends with a failure on stderr: live, msg after the failure mark
// and the fix on a Try line; plain, one line as it always was: prefix,
// plainMsg (msg when "") and the fix.
func (v *updateView) fail(prefix, msg, plainMsg string, fix out.Fix) {
	if plainMsg == "" {
		plainMsg = msg
	}
	if !v.live {
		v.errOut.Error(prefix, plainMsg, fix)
		return
	}
	v.steps.Clear()
	v.errOut.Error("", msg, fix)
}

// warn ends with a line that needs the person, on stdout: live after the
// warning mark; plain as it always was.
func (v *updateView) warn(liveText, plainText string) {
	v.say(style.Warn, liveText, plainText)
}

// The update.Progress of a live view: a bar for each download, then the
// line that settles them all.

func (v *updateView) Fetching(asset string, total int64) {
	// A short label leaves an 80 column terminal room for the bar.
	label := "Downloading"
	if asset == update.BgAsset {
		label = "Downloading the launcher"
	}
	if !v.fetching {
		v.fetching, v.fetchFrom = true, time.Now()
		v.steps.Start(label)
	} else {
		done, _ := v.steps.Counted()
		v.fetched += done
		v.steps.Text(label)
	}
	v.steps.Expect(total)
}

func (v *updateView) Write(p []byte) (int, error) { return v.steps.Write(p) }

func (v *updateView) Placing() {
	done, _ := v.steps.Counted()
	v.steps.Done(style.Good, fmt.Sprintf("Downloaded %s in %s", progress.Size(v.fetched+done), style.Duration(time.Since(v.fetchFrom))))
	v.steps.Done(style.Good, "Checked the signature and the checksum")
	v.steps.Start("Putting the new binary in place")
}

// interrupted is whether Ctrl-C (or SIGTERM) stopped the update.
func interrupted(ctx context.Context) bool { return errors.Is(ctx.Err(), context.Canceled) }
