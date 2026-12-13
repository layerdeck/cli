package update

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/release"
)

// CheckEvery is how often the daemon looks for a new release, at most.
const CheckEvery = 6 * time.Hour

// Auto is the daemon's update: it looks at the configured channel at most
// every CheckEvery, records what it found, and installs a newer release
// once quiet says nothing would be lost by a restart.
type Auto struct {
	Current   string                    // this binary's version
	Source    func(site string) *Source // NewSource in production
	Installer Installer
	Now       func() time.Time // time.Now when nil

	// ready is a newer release found earlier that waits for quiet, and
	// told whether that wait was logged.
	ready *release.Manifest
	told  bool
}

func (a *Auto) now() time.Time {
	if a.Now == nil {
		return time.Now()
	}
	return a.Now()
}

// failed records err for status and returns it.
func (a *Auto) failed(rec Record, channel string, err error) error {
	rec.CheckedAt, rec.Channel, rec.Error = a.now().UTC(), channel, err.Error()
	if werr := WriteRecord(rec); werr != nil {
		logx.Warnf("could not save the update record %s (%v)", RecordPath(), werr)
	}
	return err
}

// Check is one look. It returns the version it installed, "" when it
// installed nothing, and an error when an update was due and could not
// be found or installed: the daemon shows it as a Problem until a later
// look succeeds. A channel with no release yet is not an error.
func (a *Auto) Check(ctx context.Context, quiet func() bool) (string, error) {
	cfg, err := config.LoadReadOnly()
	if err != nil || cfg.AutoUpdate == nil || !*cfg.AutoUpdate {
		return "", nil // a config that cannot be read is a Problem of its own
	}
	channel := ChannelOf(cfg, a.Current)
	rec, err := ReadRecord()
	if err != nil {
		logx.Warnf("%v; it is written again", err)
		rec = Record{}
	}
	site, err := Site(cfg)
	if err != nil {
		return "", a.failed(rec, channel, err)
	}
	var m release.Manifest
	switch {
	case a.ready != nil && a.ready.Channel == channel:
		m = *a.ready
	case rec.Channel == channel && !rec.CheckedAt.IsZero() && a.now().Sub(rec.CheckedAt) < CheckEvery && !a.now().Before(rec.CheckedAt):
		if rec.Error != "" {
			return "", errors.New(rec.Error) // still shown, not tried again before its time
		}
		return "", nil
	default:
		a.ready, a.told = nil, false
		m, err = a.Source(site).Manifest(ctx, channel)
		var none *NoReleaseError
		if errors.As(err, &none) {
			rec = Record{CheckedAt: a.now().UTC(), Channel: channel, Tested: rec.Tested}
			if werr := WriteRecord(rec); werr != nil {
				logx.Warnf("could not save the update record %s (%v)", RecordPath(), werr)
			}
			logx.Infof("update: %v", err)
			return "", nil
		}
		if err != nil {
			return "", a.failed(rec, channel, err)
		}
		if err := Seen(channel, m, a.now()); err != nil {
			logx.Warnf("could not save the update record %s (%v)", RecordPath(), err)
		}
	}
	if Compare(m.Version, a.Current) <= 0 {
		a.ready = nil
		return "", nil
	}
	if !quiet() {
		a.ready = &m
		if !a.told {
			logx.Infof("layerdeck %s is ready on the %s channel; it is installed once no print event waits in memory and the outbox is not sending", m.Version, channel)
			a.told = true
		}
		return "", nil
	}
	a.ready, a.told = nil, false
	logx.Infof("installing layerdeck %s from the %s channel (this is %s)", m.Version, channel, a.Current)
	if err := a.Installer.Install(ctx, a.Source(site), m); err != nil {
		rec, _ = ReadRecord()
		return "", a.failed(rec, channel, fmt.Errorf("layerdeck %s could not be installed: %w", m.Version, err))
	}
	logx.Infof("installed layerdeck %s in place of %s; the daemon restarts with it", m.Version, a.Current)
	return m.Version, nil
}
