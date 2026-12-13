package watcher

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// fresh is how long an announcement is believed (Python's DISCOVERY_FRESH).
const fresh = time.Hour

// announceMax is how many serials the table keeps. Any host on the network
// can announce any serial; past this, the one heard longest ago goes.
const announceMax = 256

// DiscoveryName is the daemon's part that listens for announcements.
const DiscoveryName = "discovery"

// StateListening is the discovery part's state while it runs.
const StateListening = "listening"

// Announcements is the last announcement heard from each printer. Anything
// on the network can announce any serial: an announced address only says
// where to try first, and the pinned certificate decides. It is safe for
// concurrent use; a nil one has heard nothing.
type Announcements struct {
	mu   sync.Mutex
	seen map[string]heard
}

type heard struct {
	found driver.Found
	at    time.Time
}

// NewAnnouncements is an empty table.
func NewAnnouncements() *Announcements { return &Announcements{seen: map[string]heard{}} }

// Heard records f, heard at at. What is no longer fresh at at is dropped,
// and a new serial past announceMax pushes out the one heard longest ago.
func (a *Announcements) Heard(f driver.Found, at time.Time) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key := strings.ToUpper(f.Serial)
	if _, known := a.seen[key]; !known {
		maps.DeleteFunc(a.seen, func(_ string, h heard) bool { return at.Sub(h.at) >= fresh })
		if len(a.seen) >= announceMax {
			oldest := ""
			for k, h := range a.seen {
				if oldest == "" || h.at.Before(a.seen[oldest].at) {
					oldest = k
				}
			}
			delete(a.seen, oldest)
		}
	}
	a.seen[key] = heard{found: f, at: at}
}

// Fresh is the last announcement of serial (any case) and when it was
// heard, if that was within the last hour.
func (a *Announcements) Fresh(serial string, now time.Time) (driver.Found, time.Time, bool) {
	if a == nil {
		return driver.Found{}, time.Time{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	h, ok := a.seen[strings.ToUpper(serial)]
	if !ok || now.Sub(h.at) >= fresh {
		return driver.Found{}, time.Time{}, false
	}
	return h.found, h.at, true
}

// discoveryWorker listens for every printer's announcements into the
// table. One runs for all printers: UDP 2021 is one port.
type discoveryWorker struct {
	listener driver.Listener
	table    *Announcements
	now      func() time.Time
}

func (w *discoveryWorker) Name() string        { return DiscoveryName }
func (w *discoveryWorker) Fingerprint() string { return "" }

// Run listens until ctx ends. A port it cannot bind fails it, and the
// supervisor tries again later.
func (w *discoveryWorker) Run(ctx context.Context, report func(state, detail string)) error {
	report(StateListening, "")
	err := w.listener.Listen(ctx, func(f driver.Found) { w.table.Heard(f, w.now()) })
	if ctx.Err() != nil {
		return nil
	}
	if err == nil {
		err = errors.New("stopped listening for printer announcements")
	}
	return err
}
