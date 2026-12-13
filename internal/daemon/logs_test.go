package daemon

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
)

func TestTheDaemonServesItsRecentLogLines(t *testing.T) {
	t.Cleanup(logx.SetOutput(io.Discard)) // the log file layerdeck run sets up
	logx.KeepRecent(1000)
	t.Cleanup(func() { logx.KeepRecent(0) })
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	lines, last, err := control.GetLogs(context.Background(), netx.Dial(), r.socket, time.Second, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if last == 0 || !strings.Contains(strings.Join(lines, "\n"), "the Layerdeck daemon 2.0.0-test is running") {
		t.Fatalf("lines up to %d:\n%s", last, strings.Join(lines, "\n"))
	}
	logx.Infof("one more line")
	lines, next, err := control.GetLogs(context.Background(), netx.Dial(), r.socket, time.Second, 1000, last)
	if err != nil || next <= last || len(lines) == 0 || !strings.HasSuffix(lines[len(lines)-1], "INFO one more line") {
		t.Errorf("after %d: %q up to %d, %v", last, lines, next, err)
	}
}
