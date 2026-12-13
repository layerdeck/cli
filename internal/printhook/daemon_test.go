package printhook

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control/controltest"
)

func TestListenStepsAsideForARunningDaemon(t *testing.T) {
	controltest.Start(t)
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() { done <- Main([]string{"--listen"}, io.Discard, &stderr) }()
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(stderr.String(), "already answers the website's Test button") {
			t.Errorf("exit %d, stderr %q", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("listen did not step aside for the daemon")
	}
}

func TestALinkTellsTheDaemon(t *testing.T) {
	fake := controltest.Start(t)
	tellDaemon()
	if fake.Reloads() != 1 {
		t.Errorf("%d reloads, want 1", fake.Reloads())
	}
}

func TestTellingNoDaemonIsQuiet(t *testing.T) {
	start := time.Now()
	tellDaemon()
	if took := time.Since(start); took > time.Second {
		t.Errorf("took %s", took)
	}
}
