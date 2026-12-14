package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/hint"
)

// update's output through a pipe is the plain lines, exactly, whatever the
// environment says: no carriage return, no escape sequence. The daemon's
// automatic update never runs this command, and install.sh and
// install.ps1 run only verify and init, so this is what a script sees.
func TestUpdateThroughAPipeIsPlainExactly(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, time.Minute)
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("CI", "")
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Executable: exe, Version: "2.0.0-alpha.2", WaitSeconds: 120},
		control.Status{Version: "2.0.0-alpha.3", RunID: "run-2", Executable: exe})
	stdout, stderr := pipeOut(t), pipeOut(t)
	if code := run([]string{"update"}, stdout.w, stderr.w); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, stderr.text(t))
	}
	want := "updated " + exe + " from 2.0.0-alpha.2 to 2.0.0-alpha.3\n" +
		"the daemon restarts once no print event waits in memory and the outbox is not sending, within 2m0s...\n" +
		"the daemon runs 2.0.0-alpha.3 now. See it with: " + hint.Command("status") + "\n"
	if got, errs := stdout.text(t), stderr.text(t); got != want || errs != "" {
		t.Errorf("stdout\n got %q\nwant %q\nstderr %q", got, want, errs)
	}
}

// pipe is an os.Pipe whose read end is drained, so a command writes to a
// real file that is not a terminal.
type pipe struct {
	w    *os.File
	done chan []byte
}

func pipeOut(t *testing.T) *pipe {
	t.Helper()
	rd, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &pipe{w: w, done: make(chan []byte, 1)}
	go func() {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rd)
		_ = rd.Close()
		p.done <- buf.Bytes()
	}()
	t.Cleanup(func() { _ = w.Close() })
	return p
}

// text closes the write end and is everything written.
func (p *pipe) text(t *testing.T) string {
	t.Helper()
	_ = p.w.Close()
	select {
	case b := <-p.done:
		return string(b)
	case <-time.After(5 * time.Second):
		t.Fatal("the pipe never closed")
		return ""
	}
}

// A failure through a pipe is the sentence it always was, on stderr.
func TestUpdateFailureThroughAPipeIsPlain(t *testing.T) {
	r := newReleases(t)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{UpdateChannel: "stable"})
	stdout, stderr := pipeOut(t), pipeOut(t)
	if code := run([]string{"update"}, stdout.w, stderr.w); code != 1 {
		t.Fatalf("exit %d", code)
	}
	out, errs := stdout.text(t), stderr.text(t)
	if out != "" || errs != "layerdeck update: No layerdeck release is published on the stable channel yet.\n" {
		t.Errorf("stdout %q, stderr %q", out, errs)
	}
}

// tempLeft is the update's temp files left beside exe.
func tempLeft(t *testing.T, exe string) []string {
	t.Helper()
	left, err := filepath.Glob(filepath.Join(filepath.Dir(exe), ".layerdeck-update-*"))
	if err != nil {
		t.Fatal(err)
	}
	return left
}

// Ctrl-C mid-download (a cancelled context here; the terminal test sends
// SIGINT) removes what was downloaded and leaves the binary as it was.
func TestUpdateStoppedMidDownloadLeavesTheBinary(t *testing.T) {
	r := newReleases(t)
	r.throttle(64<<10, 4<<10, 5*time.Millisecond)
	stalled := r.stallAfter(16 << 10)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-stalled
		cancel()
	}()
	var out, errOut bytes.Buffer
	if code := runUpdate(ctx, nil, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if got := fileText(t, exe); got != "this binary" {
		t.Errorf("binary %q", got)
	}
	if left := tempLeft(t, exe); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	want := "layerdeck update: stopped. This layerdeck 2.0.0-alpha.2 is unchanged. Update later with: " + hint.Command("update") + "\n"
	if errOut.String() != want || out.String() != "" {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}
}
