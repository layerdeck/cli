package status

import (
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/style"
)

func ip(n int) *int { return &n }

func TestJobTextSaysWhatThePrinterSaid(t *testing.T) {
	for _, c := range []struct {
		job  *control.Job
		want string
	}{
		{nil, ""},
		{&control.Job{Name: "benchy", Phase: "running", Percent: ip(42), Layer: ip(12), TotalLayers: ip(80), RemainingMin: ip(94)},
			"printing benchy: 42 %, layer 12 of 80, 1h 34m left"},
		{&control.Job{Name: "benchy", Phase: "paused", Percent: ip(42)}, "paused benchy: 42 %"},
		{&control.Job{Phase: "preparing", Layer: ip(0)}, "preparing a job: layer 0"},
		{&control.Job{Name: "x", Phase: "running", RemainingMin: ip(5)}, "printing x: 5m left"},
		{&control.Job{Name: "a\x1b[2Jb\x1b]52;c;eA==\x07c\u202e", Phase: "running"}, "printing a[2Jb]52;c;eA==c"},
	} {
		if got := JobText(c.job); got != c.want {
			t.Errorf("JobText(%+v) = %q, want %q", c.job, got, c.want)
		}
	}
}

// The overview, plain and dressed, shows a printer's job.
func TestTheOverviewShowsAPrintersJob(t *testing.T) {
	st := control.Status{Daemon: control.Running, Token: control.Set, Printers: []control.Part{{
		Name: "printer/A", State: "connected", Job: &control.Job{Name: "benchy", Phase: "running", Percent: ip(42)}}}}
	want := "printing benchy: 42 %"
	if got := Text(st); !strings.Contains(got, want) {
		t.Errorf("Text:\n%s", got)
	}
	if got := Pretty(st, time.Now(), style.Terminal(false)); !strings.Contains(got, want) {
		t.Errorf("Pretty:\n%s", got)
	}
}
