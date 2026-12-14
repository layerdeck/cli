package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/style"
)

// LookFor is how long a look at the channels stands: the status screen,
// status and doctor ask the website again only after it (the screen also
// once when it opens).
const LookFor = 5 * time.Minute

// LookEvery is how often the daemon wakes to see whether a look for a new
// release is due (CheckEvery after the last).
const LookEvery = 10 * time.Minute

// LooksName is the file in the state folder that keeps the last look at
// every channel.
const LooksName = "update-channels.json"

// Looks is what the website last said of each channel, in Channels order.
// Site is the website asked; a look at another one does not count.
type Looks struct {
	Site     string                   `json:"site"`
	Channels []control.ChannelRelease `json:"channels"`
}

// LooksPath is the looks file in the state folder.
func LooksPath() string { return filepath.Join(state.Dir(), LooksName) }

// ReadLooks is the last look; an empty one when there is none, or it
// cannot be read (the next look writes it again).
func ReadLooks() Looks {
	raw, err := os.ReadFile(LooksPath())
	if err != nil {
		return Looks{}
	}
	var l Looks
	if json.Unmarshal(raw, &l) != nil {
		return Looks{}
	}
	return l
}

// WriteLooks saves l, private, in the state folder.
func WriteLooks(l Looks) error {
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return err
	}
	if _, err := state.Ensure(); err != nil {
		return err
	}
	return fsx.WriteAtomic(LooksPath(), append(data, '\n'))
}

// Of is channel's entry, and false when it was never looked at.
func (l Looks) Of(channel string) (control.ChannelRelease, bool) {
	for _, c := range l.Channels {
		if c.Channel == channel {
			return c, true
		}
	}
	return control.ChannelRelease{Channel: channel}, false
}

// Due says whether the website should be asked again: the look is of
// another site, misses a channel, or one is older than LookFor (or from
// the future, after a clock change).
func Due(l Looks, site string, now time.Time) bool {
	if l.Site != site {
		return true
	}
	for _, ch := range Channels {
		c, ok := l.Of(ch)
		t, err := time.Parse(time.RFC3339, c.TriedAt)
		if !ok || err != nil || now.Sub(t) >= LookFor || t.After(now.Add(time.Minute)) {
			return true
		}
	}
	return false
}

// Noted is l with what one look at channel on site found: m, or err. A
// failed look keeps the last good answer, so it can still be shown.
func Noted(l Looks, site, channel string, m release.Manifest, err error, now time.Time) Looks {
	if l.Site != site {
		l = Looks{Site: site}
	}
	c, _ := l.Of(channel)
	c.TriedAt = now.UTC().Format(time.RFC3339)
	c.Error, c.Unreachable = "", false
	var none *NoReleaseError
	var down *UnreachableError
	switch {
	case errors.As(err, &none):
		c.Latest, c.None, c.CheckedAt = "", true, c.TriedAt
	case err != nil:
		c.Error, c.Unreachable = err.Error(), errors.As(err, &down)
	default:
		c.Latest, c.None, c.CheckedAt = m.Version, false, c.TriedAt
	}
	out := Looks{Site: l.Site}
	for _, ch := range Channels {
		if ch == channel {
			out.Channels = append(out.Channels, c)
		} else if old, ok := l.Of(ch); ok {
			out.Channels = append(out.Channels, old)
		}
	}
	return out
}

// Look asks the website for every channel's signed manifest, as update
// --check does (the same Source.Manifest, checked with the pinned key),
// both at once, and returns what it found over the last look (ReadLooks).
// It saves nothing: Keep does. The daemon's own record of its channel is
// never touched, so a look never puts off an automatic update.
func Look(ctx context.Context, cfg config.Config, source func(site string) *Source, now func() time.Time) Looks {
	l := ReadLooks()
	site, err := Site(cfg)
	if err != nil {
		for _, ch := range Channels {
			l = Noted(l, "", ch, release.Manifest{}, err, now())
		}
		return l
	}
	src := source(site)
	type answer struct {
		m   release.Manifest
		err error
	}
	answers := make([]answer, len(Channels))
	var wg sync.WaitGroup
	for i, ch := range Channels {
		wg.Go(func() {
			m, err := src.Manifest(ctx, ch)
			answers[i] = answer{m, err}
		})
	}
	wg.Wait()
	for i, ch := range Channels {
		l = Noted(l, site, ch, answers[i].m, answers[i].err, now())
	}
	return l
}

// LookIfDue is Look when the last look is Due, and says whether it
// asked; else it is the last look.
func LookIfDue(ctx context.Context, cfg config.Config, source func(site string) *Source, now func() time.Time) (Looks, bool) {
	site, err := Site(cfg)
	if l := ReadLooks(); err == nil && !Due(l, site, now()) {
		return l, false
	}
	return Look(ctx, cfg, source, now), true
}

// Keep saves l in the state folder when that folder exists: a look never
// makes it (status and the screen run before anything else may have).
func Keep(l Looks) error {
	if fi, err := os.Stat(state.Dir()); err != nil || !fi.IsDir() {
		return nil
	}
	return WriteLooks(l)
}

// Shown is st with l in place of the looks it carries, when l is of the
// website it would show.
func Shown(st control.UpdateStatus, cfg config.Config, l Looks) control.UpdateStatus {
	site, err := Site(cfg)
	if err != nil {
		site = ""
	}
	if l.Site == site && len(l.Channels) > 0 {
		st.Site, st.Channels = l.Site, l.Channels
	}
	return st
}

// WithLooks is st with the last saved look at cfg's website.
func WithLooks(st control.UpdateStatus, cfg config.Config) control.UpdateStatus {
	return Shown(st, cfg, ReadLooks())
}

// NotChecked is a channel's text before the first look at it.
const NotChecked = "not checked yet"

// ChannelLine is one channel's line under Updates. Level is how it
// stands (Warn for a newer release of the followed channel, Good for its
// latest, Info otherwise); Failed says the last look at it failed.
type ChannelLine struct {
	Channel string
	Text    string
	Level   style.Level
	Failed  bool
}

// Report is the Updates lines: the setting, then a line per channel, the
// followed one first. Level is how the followed channel stands: Warn when
// a newer release is out, Good when this is its latest, Info otherwise.
type Report struct {
	Level   style.Level
	Setting string
	Lines   []ChannelLine
	// Remote is the line of an update started from the website, ""
	// when there is none to show, and RemoteLevel how it went.
	Remote      string
	RemoteLevel style.Level
}

// Facts is what the Updates lines are made of. Status is the update part
// of the status, with Channels from the last look; Current is the version
// the daemon runs (or this binary's, with no daemon); Daemon says whether
// a daemon runs to install a release by itself. Command is a command for
// a person to type (hint.Command when nil).
type Facts struct {
	Status  control.UpdateStatus
	Current string
	Daemon  bool
	Now     time.Time
	Command func(words ...string) string
}

// Describe is the Updates lines in the words the status screen, status,
// doctor and update --check share.
func Describe(f Facts) Report {
	if f.Command == nil {
		f.Command = hint.Command
	}
	u := f.Status
	auto := "off"
	if u.AutoUpdate {
		auto = "on"
	}
	r := Report{Level: style.Info, Setting: "auto-update " + auto + ", " + u.Channel + " channel"}
	r.Remote, r.RemoteLevel = f.remoteText()
	order := []string{u.Channel}
	for _, ch := range Channels {
		if ch != u.Channel {
			order = append(order, ch)
		}
	}
	looks := Looks{Site: u.Site, Channels: u.Channels}
	for _, ch := range order {
		c, _ := looks.Of(ch)
		text, lv := f.channelText(c, ch == u.Channel)
		if ch == u.Channel {
			r.Level = lv
		}
		r.Lines = append(r.Lines, ChannelLine{Channel: ch, Text: text, Level: lv, Failed: c.Error != ""})
	}
	return r
}

// channelText is one channel's text, and how it stands.
func (f Facts) channelText(c control.ChannelRelease, followed bool) (string, style.Level) {
	known := c.CheckedAt != ""
	result, lv := "", style.Info
	switch {
	case !known && c.Channel == Stable && !release.StableReleases:
		// No stable release can exist yet: the binary knows it.
		result, known = "none published yet", true
	case !known:
	case c.None:
		result = "none published yet"
	case Compare(c.Latest, f.Current) > 0:
		result, lv = c.Latest+" available, "+f.howToGet(c.Channel, followed), style.Warn
	case Compare(c.Latest, f.Current) == 0:
		result, lv = c.Latest+", latest", style.Good
	default:
		result, lv = c.Latest+", older than this one ("+f.Current+")", style.Good
	}
	if !followed {
		lv = style.Info
	}
	switch {
	case c.Error == "" && c.TriedAt == "" && !known:
		return NotChecked, lv
	case c.Error == "":
		return result, lv
	}
	failed := "couldn't check: " + c.Error
	if c.Unreachable {
		failed = "couldn't reach " + siteHost(f.Status.Site)
	}
	if c.CheckedAt == "" {
		if known {
			return result, lv
		}
		return failed, lv
	}
	ago := style.Ago(c.CheckedAt, f.Now)
	return failed + ", checked " + ago + " ago: " + result, lv
}

// howToGet is how a newer release of channel gets here: by itself within
// a time, with a command, or by switching to its channel.
func (f Facts) howToGet(channel string, followed bool) string {
	switch {
	case !followed:
		return "switch with " + f.Command("config", "set", "update_channel", channel)
	case !f.Status.AutoUpdate:
		return "run " + f.Command("update")
	case !f.Daemon:
		return "installs once the daemon runs, or run " + f.Command("update")
	}
	return "installs within " + style.Duration(f.nextLook())
}

// nextLook is how long until the daemon looks for, and installs, a newer
// release: its next wake-up once its last look is CheckEvery old.
func (f Facts) nextLook() time.Duration {
	wait := LookEvery
	if t, err := time.Parse(time.RFC3339, f.Status.CheckedAt); err == nil {
		if due := t.Add(CheckEvery).Sub(f.Now); due > 0 && due <= CheckEvery {
			wait += due
		}
	}
	return wait.Round(time.Minute)
}

// RemoteShownFor is how long the line of an update started from the
// website stays once it ended.
const RemoteShownFor = 24 * time.Hour

// remoteText is the line of an update started from the website, and how
// it went: "" while there is none, or it ended over RemoteShownFor ago.
func (f Facts) remoteText() (string, style.Level) {
	u := f.Status.Remote
	if u == nil {
		return "", style.Info
	}
	at, err := time.Parse(time.RFC3339, u.StartedAt)
	if err != nil || (Ended(u.State) && f.Now.Sub(at) > RemoteShownFor) {
		return "", style.Info
	}
	head := "Update started from the website at " + clock(at, f.Now)
	switch u.State {
	case StateChecking:
		return head + ", checking the signed release", style.Info
	case StateDownloading:
		return head + ", downloading " + u.To, style.Info
	case StateInstalling:
		return head + ", installing " + u.To, style.Info
	case StateRestarting:
		return head + ", restarting with " + u.To, style.Info
	case StateDone:
		return head + ", now " + u.To, style.Good
	case StateUpToDate:
		return head + ", " + u.From + " is the newest", style.Good
	case StateRefused:
		return "Update asked for from the website at " + clock(at, f.Now) + " was refused, remote_update is off. Turn it on with " +
			f.Command("config", "set", "remote_update", "true"), style.Warn
	case StateFailed:
		if u.Error != "" {
			return head + ", failed: " + u.Error, style.Bad
		}
		return head + ", failed", style.Bad
	}
	return head, style.Info
}

// clock is t as a person reads it beside now: 16:02 on the same day,
// else Dec 13 16:02, in local time.
func clock(t, now time.Time) string {
	t, now = t.Local(), now.Local()
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2 15:04")
}

// siteHost is a website without its scheme, as the screen names a server.
func siteHost(site string) string {
	if site == "" {
		return "the website"
	}
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimRight(site, "/"), "https://"), "http://")
}

// Plain is r as text lines for a pipe or a log: the setting, then each
// channel padded to one column.
func (r Report) Plain() []string {
	out := []string{r.Setting}
	if r.Remote != "" {
		out = append(out, r.Remote)
	}
	return append(out, r.ChannelLines()...)
}

// ChannelLines is r's channel lines as text, without the setting: each
// channel padded to one column, as Plain has them. version prints them.
func (r Report) ChannelLines() []string {
	out := make([]string, 0, len(r.Lines))
	for _, l := range r.Lines {
		out = append(out, fmt.Sprintf("%-12s %s", l.Channel, l.Text))
	}
	return out
}
