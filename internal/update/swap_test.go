package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// inUse makes renameFile and removeFile behave as Windows does for a
// running program: its file can be renamed (the mark moves with it), but
// not removed, nor replaced by a rename onto its name.
type inUse struct {
	mu    sync.Mutex
	paths map[string]bool
}

var errInUse = errors.New("the process cannot access the file because it is being used by another process")

func windowsFiles(t *testing.T, running ...string) *inUse {
	t.Helper()
	u := &inUse{paths: map[string]bool{}}
	for _, p := range running {
		u.paths[p] = true
	}
	oldRename, oldRemove := renameFile, removeFile
	renameFile = func(from, to string) error {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.paths[to] {
			return &os.LinkError{Op: "rename", Old: from, New: to, Err: errInUse}
		}
		if err := oldRename(from, to); err != nil {
			return err
		}
		if u.paths[from] {
			delete(u.paths, from)
			u.paths[to] = true
		}
		return nil
	}
	removeFile = func(p string) error {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.paths[p] {
			return &os.PathError{Op: "remove", Path: p, Err: errInUse}
		}
		return oldRemove(p)
	}
	t.Cleanup(func() { renameFile, removeFile = oldRename, oldRemove })
	return u
}

// run marks p as a running program's file; stop marks it as not.
func (u *inUse) run(p string)  { u.mu.Lock(); u.paths[p] = true; u.mu.Unlock() }
func (u *inUse) stop(p string) { u.mu.Lock(); delete(u.paths, p); u.mu.Unlock() }

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// The launcher keeps running from layerdeck-bg.exe.old after an update
// (exit 75 restarts only the daemon), so the next update cannot remove
// that file. It still replaces both binaries, renaming the launcher to a
// free name, and says nothing failed.
func TestASecondWindowsUpdateWorksWhileTheOldLauncherRuns(t *testing.T) {
	f := newFixture(t)
	exe := exeIn(t, "layerdeck.exe")
	bg := filepath.Join(filepath.Dir(exe), BgName)
	if err := os.WriteFile(bg, []byte("old launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := windowsFiles(t, exe, bg)
	in := Installer{Exe: exe, GOOS: "windows", GOARCH: "amd64", Aside: true}

	first := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	if err := in.Install(context.Background(), f.source(), first); err != nil {
		t.Fatal(err)
	}
	// The daemon exits with 75 and the launcher starts the new
	// layerdeck.exe; the launcher itself runs on from its .old.
	files.stop(exe + OldSuffix)
	files.run(exe)
	RemoveOld(exe)

	second := f.publish("2.0.0-alpha.4", PreRelease, nil, false)
	if err := in.Install(context.Background(), f.source(), second); err != nil {
		t.Fatalf("the second update failed: %v", err)
	}
	if read(t, exe) != string(binary(second.Version, "layerdeck_windows_amd64.exe")) || read(t, bg) != string(binary(second.Version, BgAsset)) {
		t.Errorf("not replaced: %q %q", read(t, exe), read(t, bg))
	}
	if read(t, bg+OldSuffix) != "old launcher" || read(t, bg+OldSuffix+"-2") != string(binary(first.Version, BgAsset)) {
		t.Errorf("the launchers renamed aside: %v", names(t, filepath.Dir(exe)))
	}

	// After the next sign-in nothing runs from the .old files any more,
	// and the daemon's start removes them all.
	files.stop(bg + OldSuffix)
	files.stop(exe + OldSuffix)
	RemoveOld(exe)
	got := strings.Join(names(t, filepath.Dir(exe)), " ")
	if got != "layerdeck-bg.exe layerdeck.exe" {
		t.Errorf("left in the folder: %s", got)
	}
}

// A failure half-way puts every binary back: the result is never one new
// and one old file.
func TestAFailedWindowsSwapPutsBothBinariesBack(t *testing.T) {
	exe := exeIn(t, "layerdeck.exe")
	dir := filepath.Dir(exe)
	bg := filepath.Join(dir, BgName)
	if err := os.WriteFile(bg, []byte("old launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	staged := []string{filepath.Join(dir, ".layerdeck-update-1"), filepath.Join(dir, ".layerdeck-update-2")}
	for _, p := range staged {
		if err := os.WriteFile(p, []byte("new"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	windowsFiles(t, exe, bg)
	inner := renameFile
	renameFile = func(from, to string) error {
		if from == staged[1] {
			return errors.New("access is denied")
		}
		return inner(from, to)
	}
	targets := []Target{{Path: exe, Asset: "layerdeck_windows_amd64.exe"}, {Path: bg, Asset: BgAsset}}
	err := Swap(targets, staged, true)
	var partial *PartialError
	if err == nil || errors.As(err, &partial) || !strings.Contains(err.Error(), "Nothing was replaced, the old version is back in place") {
		t.Errorf("err %v", err)
	}
	if read(t, exe) != "old binary" || read(t, bg) != "old launcher" {
		t.Errorf("not put back: %q %q", read(t, exe), read(t, bg))
	}
	if got := strings.Join(names(t, dir), " "); got != "layerdeck-bg.exe layerdeck.exe" {
		t.Errorf("left in the folder: %s", got)
	}
}

// When the old binary cannot be put back either, the error says which
// file is which version and what to rename by hand.
func TestASwapThatCannotBeUndoneSaysWhatToRename(t *testing.T) {
	exe := exeIn(t, "layerdeck.exe")
	dir := filepath.Dir(exe)
	bg := filepath.Join(dir, BgName)
	if err := os.WriteFile(bg, []byte("old launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	staged := []string{filepath.Join(dir, ".layerdeck-update-1"), filepath.Join(dir, ".layerdeck-update-2")}
	for _, p := range staged {
		if err := os.WriteFile(p, []byte("new"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := windowsFiles(t, bg)
	inner := renameFile
	renameFile = func(from, to string) error {
		if from == staged[1] {
			// Something starts the new layerdeck.exe in between.
			files.run(exe)
			return errors.New("access is denied")
		}
		return inner(from, to)
	}
	targets := []Target{{Path: exe, Asset: "layerdeck_windows_amd64.exe"}, {Path: bg, Asset: BgAsset}}
	err := Swap(targets, staged, true)
	var partial *PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("err %v, want a PartialError", err)
	}
	for _, want := range []string{exe + " is the new version and cannot be removed", "rename " + exe + OldSuffix + " to layerdeck.exe by hand"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err lacks %q: %v", want, err)
		}
	}
	if read(t, bg) != "old launcher" {
		t.Errorf("the launcher is not back: %q", read(t, bg))
	}
}

// A free .old name skips the ones an earlier update left; only NAME.old
// and NAME.old-N count as leftovers.
func TestOldNamesSkipOnesStillInUse(t *testing.T) {
	exe := exeIn(t, "layerdeck.exe")
	for _, p := range []string{exe + OldSuffix, exe + OldSuffix + "-2"} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := oldName(exe); err != nil || got != exe+OldSuffix+"-3" {
		t.Errorf("%q %v", got, err)
	}
	if err := os.WriteFile(exe+OldSuffix+"-x", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := len(leftovers(exe)); got != 2 {
		t.Errorf("%d leftovers, want 2 (not the -x one)", got)
	}
}
