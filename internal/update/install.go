package update

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
		return "", fmt.Errorf("there is no layerdeck release for %s/%s; build it from source", goos, goarch)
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
		return fmt.Sprintf("%s cannot be read (%v), so it is not replaced; install the new release by hand", exe, err)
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
		err = s.Download(ctx, m.Version, t.Asset, want, f)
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

// OldSuffix is what a replaced Windows binary is renamed to: Windows
// cannot replace a running .exe, but it can rename it.
const OldSuffix = ".old"

// renameFile is os.Rename; a test swaps it to fail one rename.
var renameFile = os.Rename

// swap puts staged in place of target. aside (Windows) renames target to
// target.old first, removing an earlier .old, and renames it back when
// the new file cannot be moved in; else staged is renamed over target,
// atomically.
func swap(target, staged string, aside bool) error {
	if !aside {
		return renameFile(staged, target)
	}
	old := target + OldSuffix
	if err := os.Remove(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot remove %s, left by the last update (%w)", old, err)
	}
	moved := true
	if err := renameFile(target, old); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("cannot rename %s to %s to make room for the new one (%w)", target, old, err)
		}
		moved = false // a launcher that was not there yet
	}
	if err := renameFile(staged, target); err != nil {
		if moved {
			if back := renameFile(old, target); back != nil {
				return fmt.Errorf("cannot move the new %s in (%w), nor put the old one back from %s (%w); rename %s to %s by hand",
					target, err, old, back, old, filepath.Base(target))
			}
		}
		return fmt.Errorf("cannot move the new %s in (%w); the old one is back in place", target, err)
	}
	return nil
}

// Swap puts each staged file in place of its target, in order. With aside
// (Windows) each target is renamed to .old first. A failure leaves the
// targets swapped so far in place and removes the staged files left.
func Swap(targets []Target, staged []string, aside bool) error {
	for i, t := range targets {
		if err := swap(t.Path, staged[i], aside); err != nil {
			for _, p := range staged[i:] {
				_ = os.Remove(p)
			}
			return err
		}
	}
	return nil
}

// Aside is whether this OS renames a running binary aside to replace it.
func Aside() bool { return runtime.GOOS == "windows" }

// RemoveOld removes what the last update renamed aside beside exe (on
// Windows; elsewhere there is none). The daemon calls it at its start.
// An old launcher may still run until the next sign-in, so a file that
// cannot be removed yet is only noted.
func RemoveOld(exe string) {
	for _, p := range []string{exe + OldSuffix, filepath.Join(filepath.Dir(exe), BgName+OldSuffix)} {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logx.Infof("%s, left by the last update, cannot be removed yet (%v); it is tried again at the next start", p, err)
		}
	}
}
