package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/progress/progresstest"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
)

// tty is a pseudo-terminal: the command writes to tty, the test reads
// what a terminal would get from the other side.
type tty struct {
	tty  *os.File
	done chan []byte
}

// openTTY is a pseudo-terminal cols columns wide, in an environment that
// takes the live view: a TERM, no NO_COLOR, no CI.
func openTTY(t *testing.T, cols int) *tty {
	t.Helper()
	ptm, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal here: %v", err)
	}
	if err := unix.IoctlSetPointerInt(int(ptm.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(ptm.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	pts, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.IoctlSetWinsize(int(pts.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: uint16(cols)}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("NO_COLOR", "")
	t.Setenv("CI", "")
	p := &tty{tty: pts, done: make(chan []byte, 1)}
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(ptm) // ends with EIO once the terminal side closes
		_ = ptm.Close()
		p.done <- buf.Bytes()
	}()
	t.Cleanup(func() { _ = pts.Close() })
	return p
}

// resize changes the terminal's width while a command runs.
func (p *tty) resize(t *testing.T, cols int) {
	if err := unix.IoctlSetWinsize(int(p.tty.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: uint16(cols)}); err != nil {
		t.Error(err)
	}
}

// raw closes the terminal side and is everything it got, with the
// terminal's own \r before each \n taken out again.
func (p *tty) raw(t *testing.T) string {
	t.Helper()
	_ = p.tty.Close()
	select {
	case b := <-p.done:
		return strings.ReplaceAll(string(b), "\r\n", "\n")
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal never closed")
		return ""
	}
}

// screenOf is what a terminal shows after raw; it fails the test on an
// escape sequence progress does not write, or a cursor left hidden.
func screenOf(t *testing.T, raw string) []string {
	t.Helper()
	lines, shown, _, unknown := progresstest.Screen(raw)
	if unknown != "" {
		t.Errorf("an unknown escape sequence %q in %q", unknown, raw)
	}
	if !shown {
		t.Errorf("the cursor is left hidden: %q", raw)
	}
	return lines
}

// In a terminal each step is live and settles into a marked line: the
// finished screen is the summary, the cursor is shown, nothing is left of
// a live line.
func TestUpdateInATerminalEndsWithTheSummary(t *testing.T) {
	r := newReleases(t)
	r.throttle(256<<10, 16<<10, 20*time.Millisecond)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, time.Minute)
	old := updateServiceRuns
	updateServiceRuns = func(ctx context.Context) bool { return true }
	t.Cleanup(func() { updateServiceRuns = old })
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Executable: exe, Version: "2.0.0-alpha.2", Now: true},
		control.Status{Version: "2.0.0-alpha.3", RunID: "run-2", Executable: exe})
	term := openTTY(t, 80)
	if code := run([]string{"update"}, term.tty, term.tty); code != 0 {
		t.Fatalf("exit %d: %q", code, term.raw(t))
	}
	raw := term.raw(t)
	lines := screenOf(t, raw)
	lit := func(s string) *regexp.Regexp { return regexp.MustCompile("^" + regexp.QuoteMeta(s) + "$") }
	want := []*regexp.Regexp{
		lit("✓ Found 2.0.0-alpha.3 on the pre-release channel"),
		regexp.MustCompile(`^✓ Downloaded 256\.0 KB in \ds$`),
		lit("✓ Checked the signature and the checksum"),
		lit("✓ Replaced 2.0.0-alpha.2 with 2.0.0-alpha.3"),
		lit("✓ Restarted the background service, now 2.0.0-alpha.3"),
	}
	if len(lines) != len(want) {
		t.Fatalf("screen %q", lines)
	}
	for i, l := range lines {
		if !want[i].MatchString(l) {
			t.Errorf("line %d: %q, want %s", i, l, want[i])
		}
	}
	if !strings.Contains(raw, "KB of 256.0 KB") || !strings.Contains(raw, "⠋") {
		t.Errorf("no progress bar or spinner was drawn: %q", raw)
	}
	if got := fileText(t, exe); got != string(r.binary("2.0.0-alpha.3", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", got[:min(len(got), 40)])
	}
}

// At 40 columns, and after a resize to 30 mid-download, no live line
// reaches the last column, so none wraps.
func TestUpdateInANarrowTerminalNeverWraps(t *testing.T) {
	r := newReleases(t)
	r.throttle(256<<10, 8<<10, 20*time.Millisecond)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	term := openTTY(t, 40)
	resized := make(chan struct{})
	go func() {
		defer close(resized)
		time.Sleep(300 * time.Millisecond)
		term.resize(t, 30)
	}()
	code := run([]string{"update"}, term.tty, term.tty)
	<-resized
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	raw := term.raw(t)
	screenOf(t, raw)
	// Each live frame starts with \r ESC[2K and ends at the next one.
	for _, frame := range strings.Split(raw, "\r\x1b[2K") {
		if strings.Contains(frame, "\n") || frame == "" {
			continue // a settled line, which may wrap like any printed line
		}
		_, _, widest, _ := progresstest.Screen(frame)
		if widest > 39 {
			t.Errorf("a %d column frame at 40 columns: %q", widest, frame)
		}
	}
	if !strings.Contains(raw, " KB of 256.0 KB") {
		t.Errorf("no counts at 40 columns: %q", raw)
	}
}

// Ctrl-C mid-download stops the update: the old binary stays, the
// download is removed, and the terminal is left clean with the cursor
// shown and one line that says so.
func TestCtrlCInATerminalLeavesItClean(t *testing.T) {
	r := newReleases(t)
	r.throttle(256<<10, 8<<10, 10*time.Millisecond)
	stalled := r.stallAfter(64 << 10)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	go func() {
		<-stalled
		time.Sleep(250 * time.Millisecond) // a few frames of the bar
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	term := openTTY(t, 80)
	if code := run([]string{"update"}, term.tty, term.tty); code != 1 {
		t.Fatalf("exit %d", code)
	}
	raw := term.raw(t)
	lines := screenOf(t, raw)
	want := []string{
		"✓ Found 2.0.0-alpha.3 on the pre-release channel",
		"✗ Stopped. This layerdeck 2.0.0-alpha.2 is unchanged",
		"  Try: update later with " + hint.Command("update"),
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("screen\n got %q\nwant %q", lines, want)
	}
	if !strings.HasSuffix(raw, "\x1b[?25h") {
		t.Errorf("the cursor is not shown last: %q", raw[max(len(raw)-40, 0):])
	}
	if got := fileText(t, exe); got != "this binary" {
		t.Errorf("binary %q", got)
	}
	if left := tempLeft(t, exe); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// --plain, NO_COLOR, TERM=dumb and CI each keep a terminal plain: the
// lines a pipe gets, with no carriage return of update's own and no
// escape sequence.
func TestPlainInATerminal(t *testing.T) {
	for _, c := range []struct {
		name, key, value string
		args             []string
	}{
		{"--plain", "", "", []string{"update", "--plain"}},
		{"NO_COLOR", "NO_COLOR", "1", []string{"update"}},
		{"TERM=dumb", "TERM", "dumb", []string{"update"}},
		{"CI", "CI", "true", []string{"update"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newReleases(t)
			r.publish("2.0.0-alpha.3", true)
			exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
			term := openTTY(t, 80)
			if c.key != "" {
				t.Setenv(c.key, c.value)
			}
			if code := run(c.args, term.tty, term.tty); code != 0 {
				t.Fatalf("exit %d", code)
			}
			raw := term.raw(t)
			if want := "updated " + exe + " from 2.0.0-alpha.2 to 2.0.0-alpha.3\n"; raw != want {
				t.Errorf("got %q, want %q", raw, want)
			}
		})
	}
}

// update --check shows a spinner only while it waits for the website,
// then the lines it always printed, each channel with its mark.
func TestUpdateCheckInATerminalEndsWithItsLines(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	var plain bytes.Buffer
	if code := run([]string{"update", "--check"}, &plain, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	term := openTTY(t, 80)
	if code := run([]string{"update", "--check"}, term.tty, term.tty); code != 0 {
		t.Fatalf("exit %d", code)
	}
	raw := term.raw(t)
	lines := screenOf(t, raw)
	want := []string{
		"layerdeck 2.0.0-alpha.2",
		"i auto-update off, pre-release channel",
		"! pre-release  2.0.0-alpha.3 available, run " + hint.Command("update"),
		"i stable       none published yet",
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") || !strings.Contains(raw, "Asking ") {
		t.Errorf("screen %q\nwant %q\nraw %q", lines, want, raw)
	}
	wantPlain := "layerdeck 2.0.0-alpha.2\nauto-update off, pre-release channel\n" +
		"pre-release  2.0.0-alpha.3 available, run " + hint.Command("update") + "\nstable       none published yet\n"
	if plain.String() != wantPlain {
		t.Errorf("plain %q\nwant  %q", plain.String(), wantPlain)
	}
}

// A daemon of another binary is left alone with a warning, not a done
// mark; one that comes back with the old version is a failure with its
// fix. Either way the screen ends clean.
func TestUpdateInATerminalSaysWhenTheDaemonStillRunsTheOldVersion(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, time.Minute)
	other := "/nix/store/0000-layerdeck/bin/layerdeck"
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: other})
	term := openTTY(t, 200)
	if code := run([]string{"update"}, term.tty, term.tty); code != 0 {
		t.Fatalf("exit %d", code)
	}
	lines := screenOf(t, term.raw(t))
	if want := "! The daemon runs " + other + ", not " + exe + ", so it still runs 2.0.0-alpha.2. " + style.Capital(update.Managed(other)); len(lines) != 5 || lines[4] != want {
		t.Errorf("screen %q\nwant last %q", lines, want)
	}

	r.publish("2.0.0-alpha.4", true)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.3", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Now: true}, control.Status{Version: "2.0.0-alpha.3", RunID: "run-2", Executable: exe})
	term = openTTY(t, 200)
	if code := run([]string{"update"}, term.tty, term.tty); code != 1 {
		t.Fatalf("exit %d", code)
	}
	lines = screenOf(t, term.raw(t))
	want := []string{"✗ The daemon started again but runs 2.0.0-alpha.3, not 2.0.0-alpha.4",
		"  Try: restart it with " + hint.Command("service", "restart")}
	if len(lines) != 6 || lines[4] != want[0] || lines[5] != want[1] {
		t.Errorf("screen %q\nwant last %q", lines, want)
	}
}

// TestUpdateDemo is not a test: with LAYERDECK_UPDATE_DEMO=1 it runs
// update in the terminal it was started from, against the fake release
// host throttled to about 3 MB/s, so the live lines can be recorded:
//
//	go test -c -o update.test ./cmd/layerdeck
//	LAYERDECK_UPDATE_DEMO=1 ./update.test -test.run TestUpdateDemo >/dev/null
//
// It writes to /dev/tty, so the test's own lines can be sent elsewhere,
// or to the file LAYERDECK_UPDATE_DEMO_OUT names.
func TestUpdateDemo(t *testing.T) {
	if os.Getenv("LAYERDECK_UPDATE_DEMO") == "" {
		t.Skip("set LAYERDECK_UPDATE_DEMO=1 to run update live in this terminal")
	}
	out := "/dev/tty"
	if file := os.Getenv("LAYERDECK_UPDATE_DEMO_OUT"); file != "" {
		out = file // a file: what a pipe gets
	}
	terminal, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Skipf("no terminal to show it in: %v", err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	r := newReleases(t)
	r.throttle(12316832, 96<<10, 30*time.Millisecond)
	r.publish("2.0.0-alpha.4", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	restartTimings(t, time.Minute)
	old := updateServiceRuns
	updateServiceRuns = func(ctx context.Context) bool { return true }
	t.Cleanup(func() { updateServiceRuns = old })
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.3", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Executable: exe, Version: "2.0.0-alpha.3", Now: true},
		control.Status{Version: "2.0.0-alpha.4", RunID: "run-2", Executable: exe})
	args := []string{"update"}
	if os.Getenv("LAYERDECK_UPDATE_DEMO") == "plain" {
		args = append(args, "--plain")
	}
	run(args, terminal, terminal)
}
