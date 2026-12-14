package update

import (
	"context"
	"errors"
	"fmt"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/release"
)

// The reason codes of a failed or refused update, as a health report
// gives them: each matches ^[a-z][a-z0-9_]{0,39}$ and never carries free
// text. The error a person reads stays on this computer.
const (
	ReasonRemoteOff   = "remote_update_off"
	ReasonConfig      = "config_unreadable"
	ReasonSite        = "site_unknown"
	ReasonUnreachable = "website_unreachable"
	ReasonNoRelease   = "no_release"
	ReasonSignature   = "signature_mismatch"
	ReasonManifest    = "manifest_invalid"
	ReasonManaged     = "managed_binary"
	ReasonDownload    = "download_failed"
	ReasonChecksum    = "checksum_mismatch"
	ReasonInstall     = "install_failed"
	ReasonPartial     = "partial_install"
	ReasonRestart     = "restart_failed"
	ReasonStopped     = "stopped"
	ReasonOther       = "update_failed"
)

// ReasonError is an update error with the reason code it reports.
type ReasonError struct {
	Code string
	Err  error
}

func (e *ReasonError) Error() string { return e.Err.Error() }
func (e *ReasonError) Unwrap() error { return e.Err }

// Reason is the reason code of an update error: the most precise one its
// chain holds, else update_failed.
func Reason(err error) string {
	var (
		managed     *ManagedError
		partial     *PartialError
		checksum    *ChecksumError
		untrusted   *UntrustedError
		none        *NoReleaseError
		unreachable *UnreachableError
		coded       *ReasonError
	)
	switch {
	case err == nil:
		return ""
	case errors.As(err, &managed):
		return ReasonManaged
	case errors.As(err, &partial):
		return ReasonPartial
	case errors.As(err, &checksum):
		return ReasonChecksum
	case errors.As(err, &untrusted):
		return ReasonSignature
	case errors.As(err, &none):
		return ReasonNoRelease
	case errors.As(err, &unreachable):
		return ReasonUnreachable
	case errors.Is(err, context.Canceled):
		return ReasonStopped
	case errors.As(err, &coded):
		return coded.Code
	}
	return ReasonOther
}

// Step hears each step of an update: the state (StateChecking,
// StateDownloading, StateInstalling) and the version it installs, "" while
// it is not known yet.
type Step func(state, to string)

// stepper is an Installer's Progress that tells a Step when the files are
// downloaded and checked and the swap starts, and remembers it.
type stepper struct {
	step    Step
	to      string
	placing bool
}

func (s *stepper) Fetching(string, int64)      {}
func (s *stepper) Write(b []byte) (int, error) { return len(b), nil }
func (s *stepper) Placing() {
	s.placing = true
	s.step(StateInstalling, s.to)
}

// install installs m with the Installer, telling step when it downloads
// and when it swaps. An error is a *ReasonError (download_failed or
// install_failed) around what failed.
func (a *Auto) install(ctx context.Context, src *Source, m release.Manifest, step Step) error {
	step(StateDownloading, m.Version)
	st := &stepper{step: step, to: m.Version}
	in := a.Installer
	in.Progress = st
	err := in.Install(ctx, src, m)
	switch {
	case err == nil:
		a.installed = m.Version
		return nil
	case st.placing:
		return &ReasonError{Code: ReasonInstall, Err: err}
	}
	return &ReasonError{Code: ReasonDownload, Err: err}
}

func noStep(string, string) {}

// InstallNow is an update the website asked for: the same verified
// install as layerdeck update, at once. It reads the configured channel's
// signed manifest itself, checks it with the pinned key, and installs the
// release it names when that is newer than this one. Nothing it installs
// comes from the request: neither a version, nor an address, nor a
// command. It returns the version it installed, "" when this one is the
// newest (never a downgrade). An error's reason code is Reason(err). The
// caller restarts the daemon.
func (a *Auto) InstallNow(ctx context.Context, step Step) (string, error) {
	if step == nil {
		step = noStep
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	step(StateChecking, "")
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return "", &ReasonError{Code: ReasonConfig, Err: err}
	}
	channel := ChannelOf(cfg, a.Current)
	site, err := Site(cfg)
	if err != nil {
		return "", &ReasonError{Code: ReasonSite, Err: err}
	}
	src := a.Source(site)
	m, err := src.Manifest(ctx, channel)
	if err != nil {
		var none *NoReleaseError
		if errors.As(err, &none) {
			logx.Infof("the website asked for an update: %v", err)
			return "", nil // nothing newer to install
		}
		return "", &ReasonError{Code: ReasonManifest, Err: err}
	}
	if serr := Seen(channel, m, a.now()); serr != nil {
		logx.Warnf("could not save the update record %s (%v)", RecordPath(), serr)
	}
	if Compare(m.Version, a.Current) <= 0 {
		logx.Infof("the website asked for an update: layerdeck %s is the newest on the %s channel", a.Current, channel)
		return "", nil
	}
	if a.installed != "" && Compare(m.Version, a.installed) <= 0 {
		return a.installed, nil // in place already, the restart waits
	}
	logx.Infof("the website asked for an update: installing layerdeck %s from the %s channel (this is %s)", m.Version, channel, a.Current)
	if err := a.install(ctx, src, m, step); err != nil {
		return "", fmt.Errorf("layerdeck %s could not be installed: %w", m.Version, err)
	}
	logx.Infof("installed layerdeck %s in place of %s; the daemon restarts with it", m.Version, a.Current)
	return m.Version, nil
}
