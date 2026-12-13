package update

import (
	"context"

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
	staged, err := Fetch(ctx, s, m, targets)
	if err != nil {
		return err
	}
	return Swap(targets, staged, in.Aside)
}
