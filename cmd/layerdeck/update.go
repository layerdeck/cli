package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const updateUsage = `usage: layerdeck update [--channel stable|pre-release] [--check] [--to VERSION] [--allow-downgrade]

Replaces this binary with the newest release of its channel, then tells a
running daemon that runs this binary to start again with it, and waits
until it runs the new version. The daemon first lets a print event in
memory reach the outbox, and a send under way end (at most 2 minutes). The website's signed manifest names
the release and each file's SHA-256; the signature is checked with the
release key built into this binary. The file comes from GitHub Releases,
over https only, and must match the manifest. A binary that a package
manager installed (in the Nix store, from Homebrew, or one this user cannot
write) is never replaced: update says how to update it there.

  --channel C        stable or pre-release, saved in the config as
                     update_channel unless with --check (default: the
                     channel of this version)
  --check            say whether a newer release is out; change nothing
  --to VERSION       install that release from GitHub instead, this one
                     again too (after verify failed)
  --allow-downgrade  allow installing an older version than this one

The website is the config's site (link saves it); with the public server
it is https://www.layerdeck.net. Exit 0 when up to date or updated, 1 when
something failed.
`

// The source of releases, and this platform; tests replace them.
var (
	updateSource = func(site string) *update.Source {
		return update.NewSource(site, "layerdeck/"+version.Version, netx.Dial())
	}
	updateGOOS   = runtime.GOOS
	updateGOARCH = runtime.GOARCH
	updateAside  = update.Aside()
	timeNow      = time.Now
)

type updateFlags struct {
	channel, to           string
	check, allowDowngrade bool
}

func parseUpdate(args []string, stderr io.Writer) (updateFlags, int, bool) {
	var f updateFlags
	fs := flag.NewFlagSet("layerdeck update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.channel, "channel", "", "")
	fs.StringVar(&f.to, "to", "", "")
	fs.BoolVar(&f.check, "check", false, "")
	fs.BoolVar(&f.allowDowngrade, "allow-downgrade", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return f, 0, false
		}
		fmt.Fprintf(stderr, "layerdeck update: %v\n%s", err, updateUsage)
		return f, 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "layerdeck update: unknown argument %q\n%s", fs.Arg(0), updateUsage)
		return f, 2, false
	}
	if f.channel != "" {
		if err := update.CheckChannel(f.channel); err != nil {
			fmt.Fprintf(stderr, "layerdeck update: %v\n", err)
			return f, 2, false
		}
	}
	if f.to != "" {
		if _, err := version.Parse(f.to); err != nil {
			fmt.Fprintf(stderr, "layerdeck update: --to %v\n", err)
			return f, 2, false
		}
	}
	return f, 0, true
}

// runUpdate is layerdeck update.
func runUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "-h" || a == "--help" {
			fmt.Fprint(stdout, updateUsage)
			return 0
		}
	}
	f, code, ok := parseUpdate(args, stderr)
	if !ok {
		return code
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck update: %v; nothing was changed\n", err)
		return 1
	}
	channel := update.ChannelOf(cfg, version.Version)
	if f.channel != "" {
		channel = f.channel
		if !f.check { // --check changes nothing
			saveChannel(cfg, channel, stderr)
		}
	}
	site, err := update.Site(cfg)
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck update: %v\n", err)
		return 1
	}
	src := updateSource(site)
	var m release.Manifest
	if f.to != "" {
		m, err = src.ReleaseManifest(ctx, f.to)
	} else {
		m, err = src.Manifest(ctx, channel)
		if err == nil {
			if serr := update.Seen(channel, m, timeNow()); serr != nil {
				logx.Warnf("could not save the update record %s (%v)", update.RecordPath(), serr)
			}
		}
		looks := update.Noted(update.ReadLooks(), site, channel, m, err, timeNow())
		if f.check {
			return checkChannels(ctx, cfg, src, site, channel, looks, m, err, stdout, stderr)
		}
		_ = update.WriteLooks(looks)
	}
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck update: %v\n", err)
		return 1
	}
	current := version.Version
	cmp := update.Compare(m.Version, current)
	switch {
	case cmp == 0 && f.to != "" && f.check:
		fmt.Fprintf(stdout, "layerdeck %s is this one; install it again with: %s\n", current, installCommand(f, m.Version))
		return 0
	case cmp == 0 && f.to == "":
		fmt.Fprintf(stdout, "layerdeck %s is the newest on the %s channel; nothing to do\n", current, channel)
		return 0
	case cmp < 0 && !f.allowDowngrade:
		what := fmt.Sprintf("the %s channel serves %s", channel, m.Version)
		if f.to != "" {
			what = "release " + m.Version
		}
		fmt.Fprintf(stdout, "%s, which is older than this layerdeck %s; nothing was changed. To install it anyway: %s\n",
			what, current, hint.Command("update", "--to", m.Version, "--allow-downgrade"))
		return boolCode(f.to != "")
	case f.check:
		fmt.Fprintf(stdout, "layerdeck %s is available (this is %s); install it with: %s\n", m.Version, current, installCommand(f, m.Version))
		untestedNotice(stdout, m)
		return 0
	}
	exe := hint.Program()
	in := update.Installer{Exe: exe, GOOS: updateGOOS, GOARCH: updateGOARCH, Aside: updateAside}
	if err := in.Install(ctx, src, m); err != nil {
		var managed *update.ManagedError
		if errors.As(err, &managed) {
			fmt.Fprintf(stderr, "layerdeck update: %s is available, but %v\n", m.Version, err)
			return 1
		}
		var partial *update.PartialError
		if errors.As(err, &partial) {
			fmt.Fprintf(stderr, "layerdeck update: the update to %s is half done: %v; the running daemon was not restarted; after the renames, finish it with: %s\n",
				m.Version, err, hint.Command("update", "--to", m.Version))
			return 1
		}
		fmt.Fprintf(stderr, "layerdeck update: %v; this layerdeck %s is unchanged; try again with: %s\n", err, current, installCommand(f, m.Version))
		return 1
	}
	logx.Infof("updated %s from %s to %s", exe, current, m.Version)
	fmt.Fprintf(stdout, "updated %s from %s to %s\n", exe, current, m.Version)
	untestedNotice(stdout, m)
	return restartRunningDaemon(ctx, exe, m.Version, stdout, stderr)
}

// checkChannels is update --check without --to: it reads the other
// channel too, saves both for the Updates lines, and prints those lines,
// the words of the status screen, status and doctor. It exits 1 only when
// the channel asked about could not be read; one with no release yet is
// not a failure.
func checkChannels(ctx context.Context, cfg config.Config, src *update.Source, site, asked string,
	looks update.Looks, m release.Manifest, err error, stdout, stderr io.Writer) int {
	for _, ch := range update.Channels {
		if ch != asked {
			other, oerr := src.Manifest(ctx, ch)
			looks = update.Noted(looks, site, ch, other, oerr, timeNow())
		}
	}
	if werr := update.WriteLooks(looks); werr != nil {
		logx.Warnf("could not save %s (%v)", update.LooksPath(), werr)
	}
	st := update.StatusOf(cfg, version.Version)
	st.Site, st.Channels = looks.Site, looks.Channels
	running := false
	if ds, derr := control.GetStatus(ctx, netx.Dial(), control.Path(), control.CallTimeout); derr == nil {
		running = ds.Daemon == control.Running
	}
	r := update.Describe(update.Facts{Status: st, Current: version.Version, Daemon: running, Now: timeNow()})
	fmt.Fprintf(stdout, "layerdeck %s\n", version.Version)
	for _, l := range r.Plain() {
		fmt.Fprintln(stdout, l)
	}
	var none *update.NoReleaseError
	switch {
	case errors.As(err, &none):
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "layerdeck update: %v\n", err)
		return 1
	}
	if update.Compare(m.Version, version.Version) > 0 {
		untestedNotice(stdout, m)
	}
	return 0
}

// installCommand is the update command that installs v again.
func installCommand(f updateFlags, v string) string {
	words := []string{"update"}
	if f.to != "" {
		words = append(words, "--to", v)
	}
	if f.allowDowngrade {
		words = append(words, "--allow-downgrade")
	}
	return hint.Command(words...)
}

func boolCode(failed bool) int {
	if failed {
		return 1
	}
	return 0
}

// saveChannel keeps channel as update_channel. A config that cannot be
// written gets the line to add; this run uses the channel anyway.
func saveChannel(cfg config.Config, channel string, stderr io.Writer) {
	if cfg.UpdateChannel == channel {
		return
	}
	err := config.Update(func(c *config.Config) (bool, error) {
		c.UpdateChannel = channel
		return true, nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck update: the channel is not saved (%v); to keep it, put this line in the config: %s\n",
			err, config.Line("update_channel", channel))
	}
}

// untestedNotice is the sentence for a platform not yet tested on a real
// machine, from the manifest's tested list.
func untestedNotice(w io.Writer, m release.Manifest) {
	if note := update.UntestedNotice(m.Tested, updateGOOS); note != "" {
		fmt.Fprintln(w, note)
	}
}

// How long update waits for the restarted daemon beyond the daemon's own
// wait for quiet, and how often it asks; tests shorten them.
var (
	restartGrace = 30 * time.Second
	restartPoll  = 500 * time.Millisecond
)

// restartRunningDaemon tells a running daemon that runs exe to start again
// with it, and waits for it to report version want: 0 when it does, or
// when no daemon runs; 1 when it did not restart with want in time. A
// daemon that runs another binary is not restarted: update cannot know
// what that one is.
func restartRunningDaemon(ctx context.Context, exe, want string, stdout, stderr io.Writer) int {
	dial, path := netx.Dial(), control.Path()
	before, err := control.GetStatus(ctx, dial, path, control.CallTimeout)
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "the running daemon did not answer (%v), so it still runs the old version; restart it with: %s\n", err, hint.Command("service", "restart"))
		return 1
	case before.Executable != "" && !sameBinary(before.Executable, exe):
		defer hint.SetProgram(before.Executable)()
		fmt.Fprintf(stdout, "the running daemon runs %s, not %s, so it was not restarted; update that binary with: %s\n",
			before.Executable, exe, hint.Command("update"))
		return 0
	}
	info, err := control.Restart(ctx, dial, path, control.CallTimeout)
	if err != nil {
		fmt.Fprintf(stderr, "the running daemon still runs the old version (%v); restart it with: %s\n", err, hint.Command("service", "restart"))
		return 1
	}
	wait := time.Duration(info.WaitSeconds) * time.Second
	if !info.Now {
		fmt.Fprintf(stdout, "the daemon restarts once no print event waits in memory and the outbox is not sending, within %s...\n", wait)
	}
	deadline := timeNow().Add(wait + restartGrace)
	for {
		st, err := control.GetStatus(ctx, dial, path, control.CallTimeout)
		switch {
		case err == nil && st.RunID != before.RunID && st.Version == want:
			fmt.Fprintf(stdout, "the daemon runs %s now; see it with: %s\n", want, hint.Command("status"))
			return 0
		case err == nil && st.RunID != before.RunID:
			fmt.Fprintf(stderr, "the daemon started again but runs %s, not %s; restart it with: %s\n", st.Version, want, hint.Command("service", "restart"))
			return 1
		case ctx.Err() != nil:
			return 1
		case !timeNow().Before(deadline):
			what := "it still runs " + before.Version
			if err != nil {
				what = fmt.Sprintf("it does not answer (%v)", err)
			}
			fmt.Fprintf(stderr, "the daemon has not started again with %s within %s: %s; see it with: %s, or restart it with: %s\n",
				want, wait+restartGrace, what, hint.Command("status"), hint.Command("service", "restart"))
			return 1
		}
		pause(ctx, restartPoll)
	}
}

// sameBinary reports whether paths a and b name the same file.
func sameBinary(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) || (runtime.GOOS == "windows" && strings.EqualFold(filepath.Clean(a), filepath.Clean(b))) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// pause waits d, or until ctx ends.
func pause(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// execSelf replaces this process with a program; a test swaps it.
var execSelf = syscall.Exec

// restartDaemon starts the daemon again after it stopped for an update.
// On Linux and macOS the new binary takes this process's place, so the
// service manager, or the terminal, keeps the same process. On Windows
// the daemon exits with launch.RestartExitCode, and layerdeck-bg.exe
// starts the new one at once.
func restartDaemon(args []string, environ []string, stderr io.Writer) int {
	exe := hint.Program()
	if runtime.GOOS == "windows" {
		logx.Infof("the daemon exits with code %d for layerdeck-bg.exe to start the updated %s", launch.RestartExitCode, exe)
		fmt.Fprintf(stderr, "layerdeck run: updated; when no service runs it, start it again with: %s\n", hint.Command("run"))
		return launch.RestartExitCode
	}
	logx.Infof("starting the updated %s in place of this daemon", exe)
	err := execSelf(exe, args, environ)
	logx.Errorf("could not start the updated %s (%v); start it again with: %s", exe, err, hint.Command("run"))
	fmt.Fprintf(stderr, "layerdeck run: could not start the updated %s (%v); start it again with: %s\n", exe, err, hint.Command("run"))
	return 1
}
