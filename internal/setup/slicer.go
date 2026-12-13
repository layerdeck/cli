package setup

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// slicerKind is a slicer init knows: its folder name, where its print
// presets live under that folder, and the menu the post-processing line
// goes in.
type slicerKind struct {
	name, folder, menu string
	// flatpak is its Flatpak id on Linux.
	flatpak string
	// presets are the preset folders under its folder; json says how a
	// preset is written (JSON for the Bambu family, INI for PrusaSlicer).
	presets []string
}

var slicerKinds = []slicerKind{
	{name: "Bambu Studio", folder: "BambuStudio", flatpak: "com.bambulab.BambuStudio",
		menu: "Prepare, then the process settings: Others, Post-processing Scripts (turn on Advanced to see it). Save the process preset.", presets: []string{"user"}},
	{name: "OrcaSlicer", folder: "OrcaSlicer", flatpak: "io.github.softfever.OrcaSlicer",
		menu: "The process settings: Others, Post-processing Scripts (in Advanced mode). Save the process preset.", presets: []string{"user"}},
	{name: "PrusaSlicer", folder: "PrusaSlicer", flatpak: "com.prusa3d.PrusaSlicer",
		menu: "Print Settings, Output options, Post-processing scripts (in Expert mode). Save the print preset.", presets: []string{"print"}},
}

// FindSlicers is the slicers whose settings folder is on this computer,
// for goos, with home and getenv as this user's. It reads their presets
// to count those that run layerdeck already, and writes nothing.
func FindSlicers(goos, home string, getenv func(string) string) []Slicer {
	var out []Slicer
	for _, k := range slicerKinds {
		for _, dir := range slicerDirs(k, goos, home, getenv) {
			if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
				continue
			}
			s := Slicer{Name: k.name, Dir: dir, Menu: k.menu}
			for _, sub := range k.presets {
				s.Hooked += hooked(filepath.Join(dir, sub))
			}
			out = append(out, s)
			break
		}
	}
	return out
}

// slicerDirs is where a slicer keeps its settings on goos.
func slicerDirs(k slicerKind, goos, home string, getenv func(string) string) []string {
	switch goos {
	case "darwin":
		return []string{filepath.Join(home, "Library", "Application Support", k.folder)}
	case "windows":
		appData := getenv("APPDATA")
		if appData == "" {
			appData = filepath.Join(home, "AppData", "Roaming")
		}
		return []string{filepath.Join(appData, k.folder)}
	}
	cfg := getenv("XDG_CONFIG_HOME")
	if cfg == "" {
		cfg = filepath.Join(home, ".config")
	}
	return []string{filepath.Join(cfg, k.folder), filepath.Join(home, ".var", "app", k.flatpak, "config", k.folder)}
}

// maxPresets bounds the presets read under one folder.
const maxPresets = 2000

// hooked counts the presets under dir whose post-processing line runs
// layerdeck.
func hooked(dir string) int {
	n, seen := 0, 0
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return nil
		}
		if ext := filepath.Ext(path); ext != ".json" && ext != ".ini" {
			return nil
		}
		if seen++; seen > maxPresets {
			return filepath.SkipAll
		}
		if runsLayerdeck(path) {
			n++
		}
		return nil
	})
	return n
}

// maxPreset bounds the size of a preset read: a preset is a few KB.
const maxPreset = 1 << 20

// runsLayerdeck says whether a preset's post-processing line names
// layerdeck: "post_process": [ … ] in a JSON preset, post_process = … in
// an INI one.
func runsLayerdeck(path string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() > maxPreset {
		return false
	}
	raw, err := os.ReadFile(path) //nolint:gosec // G304: a slicer preset in the slicer's own folder, read only
	if err != nil {
		return false
	}
	text := strings.ToLower(string(raw))
	for {
		i := strings.Index(text, "post_process")
		if i < 0 {
			return false
		}
		text = text[i+len("post_process"):]
		value := strings.TrimLeft(text, "\" :=\t")
		end := strings.IndexByte(value, '\n')
		if strings.HasPrefix(value, "[") {
			end = strings.IndexByte(value, ']')
		}
		if end < 0 {
			end = len(value)
		}
		if strings.Contains(value[:end], "layerdeck") {
			return true
		}
	}
}
