package update

import (
	"context"
	"io"

	"github.com/layerdeck/cli/internal/release"
)

// ManagedError: the binary is a package manager's; Why says how to update
// it there.
type ManagedError struct{ Why string }

func (e *ManagedError) Error() string { return e.Why }

// Installer replaces one binary with a release.
type Installer struct {
	Exe          string // the running binary, symlinks resolved
	GOOS, GOARCH string
	Aside        bool // rename the old binary aside first (Windows)
	// Progress hears how it goes, for a terminal's live lines; nil is
	// none (the daemon, a pipe).
	Progress Progress
}

// Progress hears each step of an Install.
type Progress interface {
	// Fetching is the download of the release file asset starting: total
	// bytes, -1 when the host does not say. Write then counts its bytes.
	Fetching(asset string, total int64)
	io.Writer
	// Placing is every file downloaded and checked against the signed
	// manifest, and the swap about to start.
	Placing()
}

// Install downloads release m's files for this platform from s, checks
// each against m, and puts them in place. A binary a package manager
// installed is a *ManagedError, before anything is downloaded.
func (in Installer) Install(ctx context.Context, s *Source, m release.Manifest) error {
	if why := Managed(in.Exe); why != "" {
		return &ManagedError{Why: why}
	}
	targets, err := Targets(in.Exe, in.GOOS, in.GOARCH)
	if err != nil {
		return err
	}
	staged, err := fetch(ctx, s, m, targets, in.Progress)
	if err != nil {
		return err
	}
	if in.Progress != nil {
		in.Progress.Placing()
	}
	return Swap(targets, staged, in.Aside)
}
