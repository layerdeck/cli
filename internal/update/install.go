package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/release"
)

// BgName is the Windows launcher beside layerdeck.exe, and BgAsset its
// release file.
const (
	BgName  = "layerdeck-bg.exe"
	BgAsset = "layerdeck-bg_windows_amd64.exe"
)

// AssetName is the release file of layerdeck for goos and goarch.
func AssetName(goos, goarch string) (string, error) {
	name := "layerdeck_" + goos + "_" + goarch
	if goos == "windows" {
		name += ".exe"
	}
	if !slices.Contains(release.Assets, name) {
		return "", fmt.Errorf("there is no layerdeck release for %s/%s. Build it from source", goos, goarch)
	}
	return name, nil
}

// Target is a file to put in place and the release file it comes from.
type Target struct {
	Path, Asset string
}

// Targets are the files an update replaces for exe, the running binary:
// exe itself, and on Windows layerdeck-bg.exe beside it.
func Targets(exe, goos, goarch string) ([]Target, error) {
	asset, err := AssetName(goos, goarch)
	if err != nil {
		return nil, err
	}
	out := []Target{{Path: exe, Asset: asset}}
	if goos == "windows" {
		out = append(out, Target{Path: filepath.Join(filepath.Dir(exe), BgName), Asset: BgAsset})
	}
	return out, nil
}

// Managed says why exe must not be replaced and how to update it instead,
// or "" when it may be replaced: a binary in the Nix store or Homebrew's
// Cellar, or one this user cannot replace (a package manager's, or an
// administrator's).
func Managed(exe string) string {
	slashed := filepath.ToSlash(exe)
	switch {
	case strings.HasPrefix(slashed, "/nix/store/"):
		return fmt.Sprintf("%s is in the Nix store, so Nix updates it, not layerdeck: update the package in your flake, NixOS or home-manager config, or run: nix profile upgrade layerdeck", exe)
	case strings.Contains(slashed, "/Cellar/"):
		return fmt.Sprintf("%s was installed by Homebrew, so Homebrew updates it, not layerdeck: run: brew upgrade layerdeck", exe)
	}
	fi, err := os.Stat(exe)
	if err != nil {
		return fmt.Sprintf("%s cannot be read (%v), so it is not replaced. Install the new release by hand", exe, err)
	}
	if fi.Mode().Perm()&0o200 == 0 {
		return fmt.Sprintf("%s is read-only, so it was installed by a package manager or an administrator: update it the way it was installed", exe)
	}
	dir := filepath.Dir(exe)
	probe, err := os.CreateTemp(dir, ".layerdeck-probe-*")
	if err != nil {
		return fmt.Sprintf("the folder %s cannot be written by this user (%v), so %s was installed by a package manager or an administrator: update it the way it was installed", dir, err, exe)
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return ""
}

// Fetch downloads each target's file of release m into a temp file beside
// the target and checks it. It returns the temp files, in target order;
// on an error it removes what it made.
func Fetch(ctx context.Context, s *Source, m release.Manifest, targets []Target) ([]string, error) {
	return fetch(ctx, s, m, targets, nil)
}

// fetch is Fetch, telling p (when not nil) how each download goes.
func fetch(ctx context.Context, s *Source, m release.Manifest, targets []Target, p Progress) ([]string, error) {
	var staged []string
	drop := func() {
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}
	for _, t := range targets {
		want, ok := m.Files[t.Asset]
		if !ok {
			drop()
			return nil, fmt.Errorf("the manifest of %s lists no %s", m.Version, t.Asset)
		}
		f, err := os.CreateTemp(filepath.Dir(t.Path), ".layerdeck-update-*")
		if err != nil {
			drop()
			return nil, fmt.Errorf("cannot write beside %s (%w)", t.Path, err)
		}
		staged = append(staged, f.Name())
		var w io.Writer = f
		if p != nil {
			w = &watched{f: f, p: p, asset: t.Asset}
		}
		err = s.Download(ctx, m.Version, t.Asset, want, w)
		if err == nil {
			err = f.Sync() // on disk before the rename makes it the binary
		}
		if cerr := f.Close(); err == nil && cerr != nil {
			err = cerr
		}
		if err == nil {
			err = os.Chmod(f.Name(), 0o755)
		}
		if err != nil {
			drop()
			return nil, err
		}
	}
	return staged, nil
}

// watched is a download's file that tells a Progress what comes in.
type watched struct {
	f     *os.File
	p     Progress
	asset string
}

func (w *watched) Expect(total int64) { w.p.Fetching(w.asset, total) }

func (w *watched) Write(b []byte) (int, error) {
	n, err := w.f.Write(b)
	_, _ = w.p.Write(b[:n])
	return n, err
}

// OldSuffix is what a replaced Windows binary is renamed to: Windows
// cannot replace a running .exe, but it can rename it. When NAME.old is
// still there, because the program renamed to it still runs (the
// launcher, until the next sign-in), the next update uses NAME.old-2,
// NAME.old-3 and so on.
const OldSuffix = ".old"

// maxOld bounds the names tried for a binary renamed aside.
const maxOld = 100

// renameFile and removeFile are os.Rename and os.Remove; a test swaps them
// to fail as Windows does for a file in use.
var (
	renameFile = os.Rename
	removeFile = os.Remove
)

// PartialError is an update that replaced some binaries and not the
// others, and could not put the old ones back: its sentence names each
// file's state and what to rename by hand. Installing the release again
// finishes it.
type PartialError struct{ Err error }

func (e *PartialError) Error() string { return e.Err.Error() }
func (e *PartialError) Unwrap() error { return e.Err }

// leftovers are the binaries an earlier update renamed aside from target:
// target.old and target.old-N.
func leftovers(target string) []string {
	entries, err := os.ReadDir(filepath.Dir(target))
	if err != nil {
		return nil
	}
	base := filepath.Base(target) + OldSuffix
	var out []string
	for _, e := range entries {
		name := e.Name()
		if name == base || (strings.HasPrefix(name, base+"-") && isDigits(name[len(base)+1:])) {
			out = append(out, filepath.Join(filepath.Dir(target), name))
		}
	}
	return out
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// removeLeftovers removes every leftover of target that can go, and
// returns those that cannot yet (a program still runs from them).
func removeLeftovers(target string) map[string]error {
	stuck := map[string]error{}
	for _, p := range leftovers(target) {
		if err := removeFile(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			stuck[p] = err
		}
	}
	return stuck
}

// oldName is a free name to rename target aside to.
func oldName(target string) (string, error) {
	for n := 1; n <= maxOld; n++ {
		p := target + OldSuffix
		if n > 1 {
			p += "-" + strconv.Itoa(n)
		}
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s%s to %s%s-%d are all taken by earlier updates and still in use. Sign out and in again (or restart the computer), then update again",
		target, OldSuffix, target, OldSuffix, maxOld)
}

// syncDir makes a rename in dir durable. Windows cannot sync a folder, and
// a failure only loses durability, so errors are ignored.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

// Swap puts each staged file in place of its target. Every target is
// replaced, or none is: a failure puts back what was moved and removes the
// staged files. Only when that fails too is the error a *PartialError,
// which names each file's state.
//
// Without aside each staged file is renamed over its target, atomically.
// With aside (Windows, which cannot replace a running .exe) every target
// is first renamed to a free .old name, then each new file moved in. A
// leftover .old from an earlier update is removed when it can be, and is
// never a reason to fail: the old launcher keeps running from its .old
// until the next sign-in.
func Swap(targets []Target, staged []string, aside bool) error {
	err := swapAll(targets, staged, aside)
	for _, p := range staged {
		_ = removeFile(p) // gone once moved in; a failure leaves none behind
	}
	dirs := map[string]bool{}
	for _, t := range targets {
		dirs[filepath.Dir(t.Path)] = true
	}
	for dir := range dirs {
		syncDir(dir)
	}
	return err
}

func swapAll(targets []Target, staged []string, aside bool) error {
	if !aside {
		for i, t := range targets {
			if err := renameFile(staged[i], t.Path); err != nil {
				if i == 0 {
					return fmt.Errorf("cannot move the new %s in (%w), so nothing was replaced", t.Path, err)
				}
				return &PartialError{fmt.Errorf("cannot move the new %s in (%w), after %s was replaced. %s is the old version still",
					t.Path, err, joinPaths(targets[:i]), joinPaths(targets[i:]))}
			}
		}
		return nil
	}
	for _, t := range targets {
		for p, err := range removeLeftovers(t.Path) {
			logx.Infof("%s, left by an earlier update, cannot be removed yet (%v); it is tried again at the next start", p, err)
		}
	}
	// olds[i] is where target i was renamed to; "" when it was not there
	// (a launcher not installed yet).
	olds := make([]string, len(targets))
	for i, t := range targets {
		old, err := oldName(t.Path)
		if err == nil {
			err = renameFile(t.Path, old)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		if err != nil {
			return restore(targets, olds, 0, fmt.Errorf("cannot rename %s aside to make room for the new one (%w)", t.Path, err))
		}
		olds[i] = old
	}
	for i, t := range targets {
		if err := renameFile(staged[i], t.Path); err != nil {
			return restore(targets, olds, i, fmt.Errorf("cannot move the new %s in (%w)", t.Path, err))
		}
	}
	return nil
}

// restore undoes a swap that failed with why: the new files moved in (the
// first in targets) are taken out again, and every target renamed aside is
// renamed back. It returns why with what state that left.
func restore(targets []Target, olds []string, in int, why error) error {
	var stuck []string
	for j, t := range targets {
		if j < in {
			if err := removeFile(t.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				what := fmt.Sprintf("%s is the new version and cannot be removed (%v)", t.Path, err)
				if olds[j] != "" {
					what += fmt.Sprintf(": rename %s to %s by hand", olds[j], filepath.Base(t.Path))
				}
				stuck = append(stuck, what)
				continue
			}
		}
		if olds[j] == "" {
			continue
		}
		if err := renameFile(olds[j], t.Path); err != nil {
			stuck = append(stuck, fmt.Sprintf("the old %s cannot be put back (%v): rename %s to %s by hand",
				t.Path, err, olds[j], filepath.Base(t.Path)))
		}
	}
	if stuck == nil {
		return fmt.Errorf("%w. Nothing was replaced, the old version is back in place", why)
	}
	return &PartialError{fmt.Errorf("%w. %s", why, strings.Join(stuck, ". "))}
}

func joinPaths(targets []Target) string {
	paths := make([]string, len(targets))
	for i, t := range targets {
		paths[i] = t.Path
	}
	return strings.Join(paths, " and ")
}

// Aside is whether this OS renames a running binary aside to replace it.
func Aside() bool { return runtime.GOOS == "windows" }

// RemoveOld removes what earlier updates renamed aside beside exe (on
// Windows; elsewhere there is none). The daemon calls it at its start.
// An old launcher may still run until the next sign-in, so a file that
// cannot be removed yet is only noted.
func RemoveOld(exe string) {
	for _, target := range []string{exe, filepath.Join(filepath.Dir(exe), BgName)} {
		for p, err := range removeLeftovers(target) {
			logx.Infof("%s, left by an earlier update, cannot be removed yet (%v); it is tried again at the next start", p, err)
		}
	}
}
