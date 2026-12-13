package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/version"
)

// RecordName is the update record's file in the state folder.
const RecordName = "update.json"

// Record is what the last look at a channel found: when, the version it
// serves and the platforms tested on a real machine (the manifest's
// tested), and why the last update failed, if it did.
type Record struct {
	CheckedAt time.Time `json:"checked_at"`
	Channel   string    `json:"channel"`
	Latest    string    `json:"latest"`
	Tested    []string  `json:"tested"`
	Error     string    `json:"error,omitempty"`
}

// RecordPath is the record in the state folder.
func RecordPath() string { return filepath.Join(state.Dir(), RecordName) }

// ReadRecord is the record; a zero one when there is none yet.
func ReadRecord() (Record, error) {
	raw, err := os.ReadFile(RecordPath())
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, nil
	}
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(raw, &r); err != nil {
		return Record{}, fmt.Errorf("the update record %s cannot be read (%w)", RecordPath(), err)
	}
	return r, nil
}

// WriteRecord saves r, private, in the state folder.
func WriteRecord(r Record) error {
	if r.Tested == nil {
		r.Tested = []string{}
	}
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if _, err := state.Ensure(); err != nil {
		return err
	}
	return fsx.WriteAtomic(RecordPath(), append(data, '\n'))
}

// Seen records what channel's manifest m says, now, and clears the last
// error.
func Seen(channel string, m release.Manifest, now time.Time) error {
	return WriteRecord(Record{CheckedAt: now.UTC(), Channel: channel, Latest: m.Version, Tested: m.Tested})
}

// DefaultChannel is the channel of the running version: pre-release for a
// pre-release, or a build that is not a release; else stable.
func DefaultChannel(current string) string {
	if ch, err := release.Channel(current); err == nil {
		return ch
	}
	return PreRelease
}

// ChannelOf is the configured update_channel, else DefaultChannel.
func ChannelOf(cfg config.Config, current string) string {
	if cfg.UpdateChannel != "" {
		return cfg.UpdateChannel
	}
	return DefaultChannel(current)
}

// Site is the website that describes the releases: the config's site
// (link saves it from the approval page), else the public website when
// the server is the public one. A self-hosted server's website is not
// guessed.
func Site(cfg config.Config) (string, error) {
	if cfg.Site != "" {
		return cfg.Site, nil
	}
	if api.SameServer(cfg.ServerOrDefault(), config.DefaultServer) {
		return DefaultSite, nil
	}
	return "", fmt.Errorf("the website of %s is not known, so its releases cannot be read; link this computer (link saves it), or set it with: %s",
		api.Shown(cfg.ServerOrDefault()), hint.Command("config", "set", "site", "https://WEBSITE"))
}

// Untested says whether goos is missing from tested, the manifest's list
// of platforms tested on a real machine.
func Untested(tested []string, goos string) bool { return !slices.Contains(tested, goos) }

// Compare is -1, 0 or 1 as a is older than, the same as, or newer than b.
// A version that is not SemVer (a dev build) is older than any release.
func Compare(a, b string) int {
	switch {
	case version.Newer(a, b):
		return 1
	case version.Newer(b, a):
		return -1
	}
	return 0
}

// untestedMachine is how the notice names each platform's machine.
var untestedMachine = map[string]string{"linux": "Linux computer", "darwin": "Mac", "windows": "Windows PC"}

// UntestedNotice is the spec's sentence for goos when tested does not list
// it, the same words everywhere; "" when it is tested, or not a platform
// a release is built for.
func UntestedNotice(tested []string, goos string) string {
	machine, ok := untestedMachine[goos]
	if !ok || !Untested(tested, goos) {
		return ""
	}
	return "Not yet tested on a real " + machine + ". It may not work; please report what happens."
}
