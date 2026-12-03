package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/bambu-mqtt/ftps"
)

func fileLine(name string, size int) string {
	return fmt.Sprintf("-rw-r--r--    1 0        0        %8d Jan 01 00:00 %s", size, name)
}

func dirLine(name string) string {
	return "drwxr-xr-x    2 0        0               0 Jan 01 00:00 " + name
}

// cannedLister answers LIST from a map; a folder that is not in it reads as
// empty, as on the printer.
func cannedLister(answers map[string]any, asked *[]string) lister {
	return func(_ context.Context, dir string) ([]string, error) {
		*asked = append(*asked, dir)
		switch a := answers[dir].(type) {
		case error:
			return nil, a
		case []string:
			return a, nil
		}
		return nil, nil
	}
}

func TestAFailedFolderDoesNotStopTheRest(t *testing.T) {
	var asked []string
	l := listStorage(t.Context(), cannedLister(map[string]any{
		"/":       []string{dirLine("cache"), dirLine("model")},
		"/cache":  errors.New("ftps LIST /cache: 550 Failed to change directory."),
		"/data":   []string{fileLine("secret-job.3mf", 1000)},
		"/sdcard": errors.New("ftps data handshake: read tcp: i/o timeout"),
		"/model":  []string{fileLine("a.gcode", 10)},
	}, &asked))

	if got := strings.Join(asked, " "); got != "/ /cache /data /sdcard /model" {
		t.Errorf("listed %q", got)
	}
	d := l.detail()
	for _, want := range []string{"/cache: refused (550)", "/data: 1 files (1 .3mf)", "/sdcard: failed (", "/model: 1 files (1 .gcode)"} {
		if !strings.Contains(d, want) {
			t.Errorf("detail = %q, want %q in it", d, want)
		}
	}
	if strings.Contains(d, "secret-job") || strings.Contains(d, "a.gcode") {
		t.Errorf("a file name is in the detail: %q", d)
	}
	if len(l.entries) != 4 || l.tried != 5 || l.refused != 1 {
		t.Errorf("entries %d, tried %d, refused %d", len(l.entries), l.tried, l.refused)
	}
}

func TestNoNewLoginEndsTheListingAndSaysSo(t *testing.T) {
	calls := 0
	l := listStorage(t.Context(), func(context.Context, string) ([]string, error) {
		calls++
		if calls == 2 {
			return nil, &loginError{errors.New("ftps PASS: 421 Too many connections")}
		}
		return nil, nil
	})
	if calls != 2 || !strings.Contains(l.detail(), "/cache: not listed, no new login") {
		t.Errorf("calls %d, detail %q", calls, l.detail())
	}
}

func TestSubfoldersAreListedOneLevelDownWithACap(t *testing.T) {
	top := []string{dirLine("cache"), dirLine("data")} // already in storageDirs
	answers := map[string]any{}
	for i := range 20 {
		top = append(top, dirLine(fmt.Sprintf("f%02d", i)))
		answers[fmt.Sprintf("/f%02d", i)] = []string{dirLine("deeper"), fileLine("x.3mf", 5)}
	}
	answers["/"] = top
	var asked []string
	l := listStorage(t.Context(), cannedLister(answers, &asked))

	// 4 storage folders, 16 below them, and nothing deeper.
	if len(asked) != 4+maxSubfolders {
		t.Errorf("%d folders listed: %v", len(asked), asked)
	}
	for _, dir := range asked {
		if strings.Contains(dir, "deeper") || dir == "/f16" {
			t.Errorf("listed %s", dir)
		}
	}
	if !strings.Contains(l.detail(), "/f00: 1 files (1 .3mf), 1 folders") || !strings.Contains(l.detail(), "the rest were not listed") {
		t.Errorf("detail = %q", l.detail())
	}
}

// The listing runs over the real client; only /cache's own listing gets a
// folder line added, as the fake shows none.
func TestAFileOnlyInASubfolderIsFoundAndChosen(t *testing.T) {
	p := bambutest.New(t)
	p.PutFile("/cache/sub/job.gcode.3mf", plate3MF(t))
	p.PutFile("/cache/sub/notes.txt", []byte("hello world"))
	tg := fakeTarget(p)
	rec := &recorder{}
	s := &session{dial: func() (*ftps.Client, error) {
		return ftps.Dial(t.Context(), tg.Host, tg.AccessCode, ftps.Options{
			Port: tg.FTPSPort, Timeout: tg.Timeout, Dialer: tg.Dialer, TLSConfig: rec.config("ftps", "", false),
		})
	}}
	defer s.drop()
	list := func(ctx context.Context, dir string) ([]string, error) {
		lines, err := s.list(ctx, dir)
		if dir == "/cache" {
			lines = append(lines, dirLine("sub"))
		}
		return lines, err
	}

	l := listStorage(t.Context(), list)
	f, ok := chooseFile("", l.entries)
	if !ok || f.Path != "/cache/sub/notes.txt" {
		t.Fatalf("chosen %+v, %v; entries %+v", f, ok, l.entries)
	}
	if !strings.Contains(l.detail(), "/cache/sub: 2 files (1 .gcode.3mf, 1 .txt), 0 folders") {
		t.Errorf("detail = %q", l.detail())
	}
	if strings.Contains(l.detail(), "notes") || strings.Contains(l.detail(), "job") {
		t.Errorf("a file name is in the detail: %q", l.detail())
	}
}

func TestWithChosen3MFPutsItFirstWhenItsSizeIsKnown(t *testing.T) {
	entries := []entry{{Path: "/a.3mf", Size: 5}, {Path: "/b.3mf", Size: 6}}
	got := withChosen3MF("/b.3MF", entry{Path: "/b.3MF", Size: -1}, 40, entries)
	if len(got) != 3 || got[0].Path != "/b.3MF" || got[0].Size != 40 {
		t.Errorf("candidates = %+v", got)
	}
	got = withChosen3MF("/b.3mf", entries[1], 6, entries)
	if len(got) != 2 || got[0].Path != "/b.3mf" {
		t.Errorf("a listed file is not doubled: %+v", got)
	}
	if got := withChosen3MF("/c.3mf", entry{Path: "/c.3mf", Size: -1}, -1, entries); len(got) != 2 {
		t.Errorf("an unknown size is skipped: %+v", got)
	}
	if got := withChosen3MF("/c.gcode", entry{Path: "/c.gcode"}, 9, entries); len(got) != 2 {
		t.Errorf("a non-3MF is skipped: %+v", got)
	}
	if got := withChosen3MF("", entry{Path: "/a.3mf", Size: 5}, 5, entries); len(got) != 2 {
		t.Errorf("no --file: %+v", got)
	}
}

func TestResumeIsAFailureWhenADataHandshakeDidNotResume(t *testing.T) {
	rec := &recorder{seen: []handshake{{Label: "ftps"}, {Label: "ftps"}}} // a control and a data handshake
	l := listing{tried: 1, refused: 1}
	if c := resumeCheck(rec, 1, l); c.Status != fail {
		t.Errorf("a data handshake without resumption = %+v", c)
	}
	rec = &recorder{seen: []handshake{{Label: "ftps"}, {Label: "ftps"}}} // a login again, no data
	if c := resumeCheck(rec, 2, l); c.Status != skip {
		t.Errorf("only control handshakes, every LIST refused = %+v", c)
	}
	if c := resumeCheck(rec, 2, listing{tried: 2, refused: 1, firstErr: "boom"}); c.Status != fail || c.Detail != "boom" {
		t.Errorf("a LIST that failed in another way = %+v", c)
	}
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

func TestADeadlineFailureSaysToRaiseTheTimeout(t *testing.T) {
	file := "/cache/secret-job.3mf"
	for name, err := range map[string]error{
		"os deadline": fmt.Errorf("ftps read: %w", os.ErrDeadlineExceeded),
		"net timeout": fmt.Errorf("ftps read: %w", &net.OpError{Op: "read", Err: timeoutErr{}}),
	} {
		d := failDetail("RETR failed: ", err, file)
		if !strings.Contains(d, "raise --timeout") || !strings.HasPrefix(d, "RETR failed: ftps read") {
			t.Errorf("%s: %q", name, d)
		}
	}
	d := failDetail("RETR failed: ", errors.New("ftps RETR "+file+": 450 busy"), file)
	if strings.Contains(d, "--timeout") || strings.Contains(d, "secret-job") {
		t.Errorf("a refusal: %q", d)
	}
}

type blockedPublisher struct{}

func (blockedPublisher) Publish(ctx context.Context, _ []byte) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestPublishGivesUpAfterTheTimeout(t *testing.T) {
	start := time.Now()
	err := publishWithin(t.Context(), blockedPublisher{}, nil, 50*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Errorf("err %v after %s", err, time.Since(start))
	}
}

// flakyDialer fails the control connections from the n-th on (limit 0: all
// of them from n), as a printer still closing the old session does.
type flakyDialer struct {
	countingDialer
	from, to int // control dials numbered from 1; from..to fail
}

func (d *flakyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if _, port, _ := net.SplitHostPort(address); port == d.port {
		d.mu.Lock()
		d.count++
		n := d.count
		d.mu.Unlock()
		if n >= d.from && n <= d.to {
			return nil, errors.New("connection refused: 421 Service not available, closing")
		}
	}
	return d.netDialer.DialContext(ctx, network, address)
}

func fastRetry(t *testing.T) {
	t.Helper()
	old := retryLoginAfter
	retryLoginAfter = time.Millisecond
	t.Cleanup(func() { retryLoginAfter = old })
}

func TestRangeEarlyLogsInOnceMoreWhenTheFirstLoginIsRefused(t *testing.T) {
	fastRetry(t)
	p := bambutest.New(t)
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	tg := fakeTarget(p)
	tg.Dialer = &flakyDialer{countingDialer: countingDialer{port: p.FTPSPort}, from: 2, to: 2}
	got := byID(runFTPS(t.Context(), tg, &recorder{}))
	wantStatus(t, got, "ftps.range_early", pass)
	if d := got["ftps.range_early"].Detail; !strings.Contains(d, "the first login was refused") || !strings.Contains(d, "the second") {
		t.Errorf("range_early = %q", d)
	}
}

func TestRangeEarlyFailsWhenBothLoginsAreRefused(t *testing.T) {
	fastRetry(t)
	p := bambutest.New(t)
	p.PutFile("/cache/notes.txt", []byte("hello world"))
	tg := fakeTarget(p)
	tg.Dialer = &flakyDialer{countingDialer: countingDialer{port: p.FTPSPort}, from: 2, to: 3}
	got := byID(runFTPS(t.Context(), tg, &recorder{}))
	wantStatus(t, got, "ftps.range_early", fail)
	if d := got["ftps.range_early"].Detail; !strings.Contains(d, "once more") {
		t.Errorf("range_early = %q", d)
	}
}

func TestAnInterruptedRunWritesTheReportAndGivesNoVerdict(t *testing.T) {
	p := bambutest.New(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "report.json")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	var stdout strings.Builder
	if code := runIn(ctx, spikeArgs(p, out), &stdout, io.Discard); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
	if !strings.Contains(stdout.String(), "Interrupted: the report is incomplete.") || strings.Contains(stdout.String(), "The gate") {
		t.Errorf("summary:\n%s", stdout.String())
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("the report was not written: %v", err)
	}
}

func TestAnInterruptedCaptureWritesNothing(t *testing.T) {
	p := bambutest.New(t)
	t.Setenv("LAYERDECK_ACCESS_CODE", p.AccessCode)
	out := filepath.Join(t.TempDir(), "loads.json")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var stderr strings.Builder
	args := []string{"capture", "--host", p.Host, "--serial", p.Serial, "--mqtt-port", p.MQTTPort, "--out", out, "--no-discover"}
	if code := runIn(ctx, args, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "interrupted") {
		t.Errorf("exit %d, stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("a capture was written")
	}
}

// After the first Ctrl-C the signal handler is removed, so a second one ends
// the process.
func TestTheSignalIsGivenBackOnceTheContextIsDone(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var mu sync.Mutex
	stopped := make(chan struct{})
	go stopWhenDone(ctx, func() { mu.Lock(); close(stopped); mu.Unlock() })
	select {
	case <-stopped:
		t.Fatal("stop ran before the context was done")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop was not called after the context was done")
	}
}
