package watcher

import (
	"fmt"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

func TestAJobIsReportedOnceAcrossReconnects(t *testing.T) {
	var tr Tracker
	now := time.Unix(1764500000, 0)
	running := driver.Job{Phase: driver.PhaseRunning, Key: "42", StartedAt: now}
	if got := tr.Observe(running, now); len(got) != 1 || got[0].State != "started" {
		t.Fatalf("first sight = %+v", got)
	}
	// A reconnect replays the same job: nothing new.
	if got := tr.Observe(running, now.Add(time.Minute)); len(got) != 0 {
		t.Fatalf("again = %+v", got)
	}
	done := driver.Job{Phase: driver.PhaseFinished, Key: "42"}
	if got := tr.Observe(done, now.Add(time.Hour)); len(got) != 1 || got[0].State != "completed" {
		t.Fatalf("end = %+v", got)
	}
	if got := tr.Observe(done, now.Add(2*time.Hour)); len(got) != 0 {
		t.Fatalf("a second end = %+v", got)
	}
}

// An end with no key is not the active job's end: Python ends a job only
// under its own key.
func TestAnEndWithoutAKeyEndsNothing(t *testing.T) {
	var tr Tracker
	now := time.Unix(1764500000, 0)
	tr.Observe(driver.Job{Phase: driver.PhaseRunning, Key: "42", StartedAt: now}, now)
	for _, phase := range []driver.Phase{driver.PhaseFinished, driver.PhaseFailed} {
		if got := tr.Observe(driver.Job{Phase: phase}, now); len(got) != 0 || tr.Active() != "42" {
			t.Fatalf("%s with no key = %+v, active %q", phase, got, tr.Active())
		}
	}
	if got := tr.Observe(driver.Job{Phase: driver.PhaseFailed, Key: "42"}, now); len(got) != 1 || got[0].State != "failed" {
		t.Fatalf("the keyed end = %+v", got)
	}
}

func TestIdleWithoutAnEndReportsNothing(t *testing.T) {
	var tr Tracker
	now := time.Unix(1764500000, 0)
	tr.Observe(driver.Job{Phase: driver.PhaseRunning, Key: "42", StartedAt: now}, now)
	if got := tr.Observe(driver.Job{Phase: driver.PhaseIdle}, now); len(got) != 0 || tr.Active() != "" {
		t.Fatalf("idle = %+v, active %q", got, tr.Active())
	}
	// The job's end, seen later, has no job to end.
	if got := tr.Observe(driver.Job{Phase: driver.PhaseFinished, Key: "42"}, now); len(got) != 0 {
		t.Fatalf("late end = %+v", got)
	}
}

func TestAJobWithNoKeyIsNeverReported(t *testing.T) {
	var tr Tracker
	if got := tr.Observe(driver.Job{Phase: driver.PhaseRunning}, time.Now()); len(got) != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestTheTrackerRemembersFiftyJobs(t *testing.T) {
	var tr Tracker
	now := time.Unix(1764500000, 0)
	for i := range 51 {
		tr.Observe(driver.Job{Phase: driver.PhaseRunning, Key: fmt.Sprint(i), StartedAt: now}, now)
	}
	// Job 0 is forgotten, so seeing it again reports it again (the server
	// is idempotent); job 50 is remembered.
	if got := tr.Observe(driver.Job{Phase: driver.PhaseRunning, Key: "0", StartedAt: now}, now); len(got) != 1 {
		t.Fatalf("job 0 again = %+v", got)
	}
	if got := tr.Observe(driver.Job{Phase: driver.PhaseRunning, Key: "50", StartedAt: now}, now); len(got) != 0 {
		t.Fatalf("job 50 again = %+v", got)
	}
}
