package watcher

import (
	"strconv"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// Filament loads outside a print (Python 1.6.13's LoadDetector, its settling
// half; docs/contracts/print-events.md, "Filament loads"). The driver says
// which loads finished; the watcher holds each for loadSettle, in which a
// job that starts claims it (a job loads its own first filament, and that
// purge is the job's), then reports it through the outbox.
const (
	// loadSettle is how long a finished load waits for a job to claim it.
	loadSettle = 20 * time.Second
	// loadBucket is the time bucket of a load's key: two reports of one
	// slot's load inside one bucket are one load to the server.
	loadBucket = 600
)

// LoadBody is one body of POST /v1/printers/{id}/filament-loads, Python's
// LoadDetector._event.
type LoadBody struct {
	LoadKey    string          `json:"load_key"`
	Slot       int             `json:"slot"`
	Extruder   int             `json:"extruder"`
	OccurredAt string          `json:"occurred_at"`
	Tray       driver.Filament `json:"tray"`
	// PreviousSlot is set when the slot that fed the extruder before is
	// known; AMSUnit for a slot of an AMS, not an external holder.
	PreviousSlot *int `json:"previous_slot,omitempty"`
	AMSUnit      *int `json:"ams_unit,omitempty"`
}

// loadBody is a load's body: the key "<slot>@<bucket>", and each tray field
// cut to the server's length.
func loadBody(l driver.Load) LoadBody {
	f := l.Filament
	return LoadBody{
		LoadKey:    strconv.Itoa(l.Slot) + "@" + strconv.FormatInt(floorDiv(l.At.Unix(), loadBucket), 10),
		Slot:       l.Slot,
		Extruder:   l.Extruder,
		OccurredAt: utc(l.At),
		Tray: driver.Filament{
			Material: pyfmt.Cut(f.Material, 40), Name: pyfmt.Cut(f.Name, 100), ColourHex: pyfmt.Cut(f.ColourHex, 9),
			FilamentID: pyfmt.Cut(f.FilamentID, 20), TrayUUID: pyfmt.Cut(f.TrayUUID, 32), TagUID: pyfmt.Cut(f.TagUID, 20),
		},
		PreviousSlot: l.PreviousSlot,
		AMSUnit:      l.Unit,
	}
}

// floorDiv is Python's a // b for b > 0.
func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

type settlingLoad struct {
	load driver.Load
	done time.Time // when the watcher heard it finished
}

// loadSettler holds finished loads through their settle time. The event
// loop's only.
type loadSettler struct {
	waiting []settlingLoad
}

// observe takes one event's loads, heard at now, and returns the bodies of
// the loads that settled.
func (s *loadSettler) observe(r driver.LoadReport, now time.Time) []LoadBody {
	for _, l := range r.Finished {
		s.waiting = append(s.waiting, settlingLoad{l, now})
	}
	return s.tick(now, r.InJob)
}

// tick returns the bodies of the loads past their settle time. While a job
// may hold the printer, it claims every load still settling.
func (s *loadSettler) tick(now time.Time, inJob bool) []LoadBody {
	if inJob {
		s.waiting = nil
	}
	var done []LoadBody
	kept := s.waiting[:0]
	for _, w := range s.waiting {
		if now.Sub(w.done) >= loadSettle {
			done = append(done, loadBody(w.load))
		} else {
			kept = append(kept, w)
		}
	}
	s.waiting = kept
	return done
}

// reset forgets the loads still settling, as Python's detector does on
// each connect.
func (s *loadSettler) reset() { s.waiting = nil }
