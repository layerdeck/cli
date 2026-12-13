package version

import "runtime/debug"

// Build is the commit and the commit's time this binary was built from:
// Commit and Date when the build set them, else what the Go toolchain
// recorded from git (a plain `go build` or `task build`), with "+dirty"
// for a tree with uncommitted changes. "unknown" when neither says.
func Build() (commit, date string) {
	commit, date = Commit, Date
	if commit != "" && date != "" {
		return commit, date
	}
	var rev, at string
	dirty := false
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.time":
				at = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}
	if commit == "" {
		commit = rev
		if len(commit) > 12 {
			commit = commit[:12]
		}
		if commit != "" && dirty {
			commit += "+dirty"
		}
	}
	if date == "" {
		date = at
	}
	if commit == "" {
		commit = "unknown"
	}
	if date == "" {
		date = "unknown"
	}
	return commit, date
}
