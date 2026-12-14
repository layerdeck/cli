package update

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/release"
)

// CheckEvery is how often the daemon looks for a new release, at most.
const CheckEvery = 6 * time.Hour

// FreshFor is how long a manifest read earlier is trusted to install
// from: an older one is read and checked again first, and only what the
// website still serves is installed.
const FreshFor = 5 * time.Minute

// Auto is the daemon's update: it looks at the configured channel at most
// every CheckEvery, records what it found, and installs a newer release
// once quiet says nothing would be lost by a restart.
type Auto struct {
	Current   string                    // this binary's version
	Source    func(site string) *Source // NewSource in production
	Installer Installer
	Now       func() time.Time // time.Now when nil

	// mu keeps a look and an install the website asked for (InstallNow)
	// from running at once.
	mu sync.Mutex
	// ready is a newer release found at readyAt that waits for quiet,
	// and told whether that wait was logged.
	ready   *release.Manifest
	readyAt time.Time
	told    bool
	// installed is the version put in place, which the restart waits to
	// run; "" before.
	installed string
}

// LookOptions is what one automatic look is given: Quiet says whether a restart
// would lose nothing now. Hint is a newer version the event stream's
// release event named ("" for none): when the last look did not find it,
// the manifest is read now, not CheckEvery after the last look. The
// version installed always comes from the signed manifest, never from the
// hint. Step hears the install's steps (nil for none).
type LookOptions struct {
	Quiet func() bool
	Hint  string
	Step  Step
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
	return a.Run(ctx, LookOptions{Quiet: quiet})
}

// Run is Check with a hint and steps (see LookOptions).
func (a *Auto) Run(ctx context.Context, l LookOptions) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	quiet, step := l.Quiet, l.Step
	if step == nil {
		step = noStep
	}
	if a.installed != "" {
		return a.installed, nil // in place already, the restart waits
	}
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
	found := a.now()
	switch {
	case a.ready != nil && a.ready.Channel == channel:
		m, found = *a.ready, a.readyAt
	case rec.Channel == channel && !rec.CheckedAt.IsZero() && a.now().Sub(rec.CheckedAt) < CheckEvery && !a.now().Before(rec.CheckedAt) &&
		!hinted(l.Hint, rec.Latest):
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
		a.ready, a.readyAt = &m, found
		if !a.told {
			logx.Infof("layerdeck %s is ready on the %s channel; it is installed once no print event waits in memory and the outbox is not sending", m.Version, channel)
			a.told = true
		}
		return "", nil
	}
	a.ready, a.told = nil, false
	if age := a.now().Sub(found); age >= FreshFor || age < 0 {
		// The release may have been withdrawn while the daemon was busy.
		again, err := a.Source(site).Manifest(ctx, channel)
		var none *NoReleaseError
		if errors.As(err, &none) {
			logx.Infof("layerdeck %s is no longer served on the %s channel, so it is not installed: %v", m.Version, channel, err)
			return "", nil
		}
		if err != nil {
			return "", a.failed(rec, channel, err)
		}
		if serr := Seen(channel, again, a.now()); serr != nil {
			logx.Warnf("could not save the update record %s (%v)", RecordPath(), serr)
		}
		if again.Version != m.Version {
			logx.Infof("the %s channel now serves layerdeck %s, not %s found earlier", channel, again.Version, m.Version)
		}
		m = again
		if Compare(m.Version, a.Current) <= 0 {
			return "", nil
		}
	}
	logx.Infof("installing layerdeck %s from the %s channel (this is %s)", m.Version, channel, a.Current)
	if err := a.install(ctx, a.Source(site), m, step); err != nil {
		rec, _ = ReadRecord()
		return "", a.failed(rec, channel, fmt.Errorf("layerdeck %s could not be installed: %w", m.Version, err))
	}
	logx.Infof("installed layerdeck %s in place of %s; the daemon restarts with it", m.Version, a.Current)
	return m.Version, nil
}

// hinted says whether a release event named a version newer than latest,
// the one the last look found.
func hinted(hint, latest string) bool {
	return hint != "" && Compare(hint, latest) > 0
}
