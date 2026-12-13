package watcher

import (
	"regexp"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// serialShape is a serial the bridge follows (Python's SERIAL_SHAPE): it
// becomes part of the worker's name and of the messages.
var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// Set is the daemon's WatcherSet: one Watcher for each printer of the
// config with a printer_id (the account knows it) and a well-formed
// serial, each named "printer/<serial>". The supervisor keeps a running
// watcher whose name and fingerprint are unchanged, so a new Watcher made
// here for it is never run.
//
// When the driver listens for announcements, the set also has the part
// that hears them for every printer (DiscoveryName).
type Set struct {
	Driver driver.Driver
	Deps   Deps
}

var _ daemon.WatcherSet = (*Set)(nil)

// Workers is one watcher per followed printer, in the config's order.
// "ams_preview": false turns previews off for every one; "enabled": false
// turns one printer's watcher off.
func (s *Set) Workers(cfg config.Config) []daemon.Worker {
	deps := s.Deps
	if cfg.AMSPreview != nil && !*cfg.AMSPreview {
		deps.NoPreviews = true
	}
	seen := map[string]bool{}
	var out []daemon.Worker
	for _, p := range cfg.Printers {
		if p.PrinterID == "" || !serialShape.MatchString(p.Serial) || seen[p.Serial] {
			continue
		}
		// The first entry for a serial decides, on or off.
		seen[p.Serial] = true
		if !p.On() {
			continue
		}
		out = append(out, New(s.Driver, p, deps))
	}
	// One part listens for every printer's announcements, while any is
	// followed.
	if l, ok := s.Driver.(driver.Listener); ok && deps.Heard != nil && len(out) > 0 {
		now := deps.Now
		if now == nil {
			now = time.Now
		}
		out = append(out, &discoveryWorker{listener: l, table: deps.Heard, now: now})
	}
	return out
}
