package watcher

import (
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

func TestTheProgressBody(t *testing.T) {
	n := func(v int) *int { return &v }
	if p := progressBody(driver.Job{Percent: nil}); p != nil {
		t.Fatalf("no percent: %+v", p)
	}
	if p := progressBody(driver.Job{Percent: n(101)}); p != nil {
		t.Fatalf("101 %%: %+v", p)
	}
	p := progressBody(driver.Job{Percent: n(40), Layer: n(0), TotalLayers: n(0), RemainingMin: n(2_000_000)})
	if p == nil || p.Percent != 40 || p.Layer == nil || *p.Layer != 0 || p.TotalLayers != nil || p.RemainingMin != nil {
		t.Fatalf("body = %+v: layer 0 is kept, 0 total layers and a count over the limit are left out", p)
	}
}

func TestThePacer(t *testing.T) {
	n := func(v int) *int { return &v }
	start := time.Unix(1764500000, 0)
	job := func(percent, layer int) driver.Job {
		return driver.Job{Phase: driver.PhaseRunning, Key: "j", Percent: n(percent), Layer: n(layer)}
	}
	var p pacer
	if p.due(job(1, 1), false, start) != nil {
		t.Fatal("due before the start event is saved")
	}
	if p.due(driver.Job{Phase: driver.PhasePreparing, Key: "j", Percent: n(0)}, true, start) != nil {
		t.Fatal("due while preparing")
	}
	if p.due(job(1, 1), true, start) == nil {
		t.Fatal("the first report is due at once")
	}
	if p.due(job(2, 2), true, start.Add(19*time.Second)) != nil {
		t.Fatal("due within 20 s")
	}
	if p.due(job(2, 2), true, start.Add(20*time.Second)) == nil {
		t.Fatal("a change is due after 20 s")
	}
	if p.due(job(2, 2), true, start.Add(79*time.Second)) != nil {
		t.Fatal("nothing changed: due before the 60 s keepalive")
	}
	if p.due(job(2, 2), true, start.Add(80*time.Second)) == nil {
		t.Fatal("the keepalive is due after 60 s")
	}
	p.hold(start.Add(10 * time.Minute))
	if p.due(job(3, 3), true, start.Add(5*time.Minute)) != nil {
		t.Fatal("due while held")
	}
	p.end("j")
	if p.due(job(4, 4), true, start.Add(time.Hour)) != nil {
		t.Fatal("due after the server ended the job")
	}
	other := job(1, 1)
	other.Key = "k"
	if p.due(other, true, start.Add(time.Hour)) == nil {
		t.Fatal("another job is due at once")
	}
}
