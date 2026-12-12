// Package drivertest is the conformance suite every printer driver passes:
// a driver's own test supplies a Harness around its fake printer and calls
// Run.
package drivertest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// Step is a moment of a job, which the harness makes its fake printer report.
type Step string

const (
	StepPrepare Step = "prepare"
	StepRun     Step = "run"
	StepFinish  Step = "finish"
	StepFail    Step = "fail"
)

// Harness is one driver around a fake printer.
type Harness interface {
	// Driver is the driver under test, set to reach the fake printer and
	// to find nothing on the real network.
	Driver() driver.Driver
	// Printer is the fake printer's settings, trusted.
	Printer() driver.Printer
	// Report makes the fake printer report one step of the job named key.
	Report(t *testing.T, key string, step Step)
	// Distrust returns settings that pin some other certificate.
	Distrust(p driver.Printer) driver.Printer
}

// Run is the suite.
func Run(t *testing.T, h Harness) {
	t.Run("Family", func(t *testing.T) {
		if h.Driver().Family() == "" {
			t.Fatal("a driver names its family")
		}
	})
	t.Run("DiscoverReturnsWithinItsWait", func(t *testing.T) {
		start := time.Now()
		if _, err := h.Driver().Discover(t.Context(), 200*time.Millisecond); err != nil {
			t.Fatalf("Discover: %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("Discover took %s for a 200 ms wait", time.Since(start))
		}
	})
	t.Run("TheFirstEventIsACompleteSnapshot", func(t *testing.T) {
		s := open(t, h, h.Printer())
		ev := next(t, s)
		if !ev.Snapshot || !ev.TraysChanged || !ev.Trays.Complete || ev.At.IsZero() {
			t.Fatalf("first event = %+v", ev)
		}
	})
	t.Run("AJobGoesFromPreparingToFinished", func(t *testing.T) {
		s := open(t, h, h.Printer())
		next(t, s)
		want := []driver.Phase{driver.PhasePreparing, driver.PhaseRunning, driver.PhaseFinished}
		for i, step := range []Step{StepPrepare, StepRun, StepFinish} {
			h.Report(t, "conformance-1", step)
			ev := next(t, s)
			if ev.Job.Phase != want[i] || ev.Job.Key != "conformance-1" || ev.Snapshot {
				t.Fatalf("after %s: job %+v, snapshot %v", step, ev.Job, ev.Snapshot)
			}
			if ev.Job.StartedAt.IsZero() {
				t.Fatalf("after %s: a job with a key has a start", step)
			}
		}
	})
	t.Run("AFailedJobFails", func(t *testing.T) {
		s := open(t, h, h.Printer())
		next(t, s)
		h.Report(t, "conformance-2", StepRun)
		next(t, s)
		h.Report(t, "conformance-2", StepFail)
		if ev := next(t, s); ev.Job.Phase != driver.PhaseFailed {
			t.Fatalf("job = %+v", ev.Job)
		}
	})
	t.Run("SettingsAPersonMustFix", func(t *testing.T) {
		d, p := h.Driver(), h.Printer()
		noAddress, noCode := p, p
		noAddress.Address, noCode.AccessCode = "", ""
		wrongCode := p
		wrongCode.AccessCode += "0"
		for name, c := range map[string]struct {
			p    driver.Printer
			want error
		}{
			"no address":          {noAddress, driver.ErrNoAddress},
			"no access code":      {noCode, driver.ErrNoAccessCode},
			"wrong access code":   {wrongCode, driver.ErrAccessRefused},
			"another certificate": {h.Distrust(p), driver.ErrCertificateChanged},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			s, err := d.Connect(ctx, c.p)
			cancel()
			if s != nil {
				_ = s.Close()
			}
			if !errors.Is(err, c.want) || !driver.NeedsPerson(err) {
				t.Errorf("%s: Connect = %v, want %v", name, err, c.want)
			}
		}
	})
	t.Run("CloseEndsEvents", func(t *testing.T) {
		s := open(t, h, h.Printer())
		next(t, s)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case _, ok := <-s.Events():
			if ok {
				t.Fatal("an event after Close")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Events stays open after Close")
		}
		if err := s.Close(); err != nil {
			t.Fatalf("a second Close: %v", err)
		}
	})
	t.Run("ChecksPassForAGoodPrinter", func(t *testing.T) {
		checks := h.Driver().Checks(t.Context(), h.Printer())
		if len(checks) == 0 {
			t.Fatal("no checks")
		}
		for _, c := range checks {
			if c.ID == "" || c.Level != driver.LevelOK {
				t.Errorf("check %+v", c)
			}
		}
	})
}

func open(t *testing.T, h Harness, p driver.Printer) driver.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	s, err := h.Driver().Connect(ctx, p)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func next(t *testing.T, s driver.Session) driver.Event {
	t.Helper()
	select {
	case ev, ok := <-s.Events():
		if !ok {
			t.Fatalf("events closed: %v", s.Err())
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5 s")
	}
	return driver.Event{}
}
