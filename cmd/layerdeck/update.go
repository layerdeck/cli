package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const updateUsage = `usage: layerdeck update [--channel stable|pre-release] [--check] [--to VERSION] [--allow-downgrade] [--plain]

Replaces this binary with the newest release of its channel, then tells a
running daemon that runs this binary to start again with it, and waits
until it runs the new version. The daemon first lets a print event in
memory reach the outbox, and a send under way end (at most 2 minutes). The website's signed manifest names
the release and each file's SHA-256. The signature is checked with the
release key built into this binary. The file comes from GitHub Releases,
over https only, and must match the manifest. A binary that a package
manager installed (in the Nix store, from Homebrew, or one this user cannot
write) is never replaced: update says how to update it there.

  --channel C        stable or pre-release, saved in the config as
                     update_channel unless with --check (default: the
                     channel of this version)
  --check            say whether a newer release is out. Change nothing
  --to VERSION       install that release from GitHub instead, this one
                     again too (after verify failed)
  --allow-downgrade  allow installing an older version than this one
  --plain            print the plain lines, as to a pipe: no spinner, no
                     progress bar (also with NO_COLOR, TERM=dumb or CI)

The website is the config's site (link saves it). With the public server
it is https://www.layerdeck.net. In a terminal each step is shown live and
then settles into a line with a mark. Exit 0 when up to date or updated, 1 when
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
	channel, to                  string
	check, allowDowngrade, plain bool
}

func parseUpdate(args []string, stderr io.Writer) (updateFlags, int, bool) {
	var f updateFlags
	fs := flag.NewFlagSet("layerdeck update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.channel, "channel", "", "")
	fs.StringVar(&f.to, "to", "", "")
	fs.BoolVar(&f.check, "check", false, "")
	fs.BoolVar(&f.allowDowngrade, "allow-downgrade", false, "")
	fs.BoolVar(&f.plain, "plain", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return f, 0, false
		}
		usageError(stderr, "layerdeck update: ", err.Error(), updateUsage)
		return f, 2, false
	}
	e := out.New(stderr, os.Getenv, f.plain)
	if fs.NArg() > 0 {
		usageError(stderr, "layerdeck update: ", fmt.Sprintf("unknown argument %q", fs.Arg(0)), updateUsage)
		return f, 2, false
	}
	if f.channel != "" {
		if err := update.CheckChannel(f.channel); err != nil {
			e.Error("layerdeck update: ", err.Error(), out.Fix{})
			return f, 2, false
		}
	}
	if f.to != "" {
		if _, err := version.Parse(f.to); err != nil {
			e.Error("layerdeck update: ", "--to "+err.Error(), out.Fix{})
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
	// Ctrl-C ends the download, removes what it wrote and leaves this
	// binary as it was, and the terminal clean.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	v := newUpdateView(stdout, stderr, os.Getenv, f.plain)
	defer v.close()
	cfg, err := config.Load()
	if err != nil {
		v.fail("layerdeck update: ", err.Error()+". Nothing was changed", "", out.Fix{})
		return 1
	}
	channel := update.ChannelOf(cfg, version.Version)
	if f.channel != "" {
		channel = f.channel
		if !f.check { // --check changes nothing
			saveChannel(cfg, channel, v.errOut)
		}
	}
	site, err := update.Site(cfg)
	if err != nil {
		v.fail("layerdeck update: ", err.Error(), "", out.Fix{})
		return 1
	}
	src := updateSource(site)
	var m release.Manifest
	if f.to != "" {
		v.start(fmt.Sprintf("Reading release %s and checking its signature", f.to))
		m, err = src.ReleaseManifest(ctx, f.to)
	} else {
		if f.check {
			v.start("Asking " + api.Shown(site) + " for the newest releases")
		} else {
			v.start(fmt.Sprintf("Reading the %s channel's release and checking its signature", channel))
		}
		m, err = src.Manifest(ctx, channel)
		if err == nil {
			if serr := update.Seen(channel, m, timeNow()); serr != nil {
				logx.Warnf("could not save the update record %s (%v)", update.RecordPath(), serr)
			}
		}
		looks := update.Noted(update.ReadLooks(), site, channel, m, err, timeNow())
		if f.check {
			return checkChannels(ctx, cfg, src, site, channel, looks, m, err, v, stdout, stderr)
		}
		_ = update.WriteLooks(looks)
	}
	if f.check {
		v.clear() // --check --to: a spinner while it waits, then its lines
	}
	if err != nil {
		v.fail("layerdeck update: ", err.Error(), "", out.Fix{})
		return 1
	}
	current := version.Version
	cmp := update.Compare(m.Version, current)
	switch {
	case cmp == 0 && f.to != "" && f.check:
		again := installCommand(f, m.Version)
		v.out.Line(style.Good, fmt.Sprintf("%s is this one. Install it again with: %s", current, again),
			fmt.Sprintf("layerdeck %s is this one. Install it again with: %s", current, again))
		return 0
	case cmp == 0 && f.to == "":
		v.say(style.Good, fmt.Sprintf("%s is the newest on the %s channel. Nothing to do.", current, channel),
			fmt.Sprintf("layerdeck %s is the newest on the %s channel. Nothing to do", current, channel))
		return 0
	case cmp < 0 && !f.allowDowngrade:
		what := fmt.Sprintf("the %s channel serves %s", channel, m.Version)
		if f.to != "" {
			what = "release " + m.Version
		}
		anyway := hint.Command("update", "--to", m.Version, "--allow-downgrade")
		v.warn(fmt.Sprintf("%s, which is older than this layerdeck %s. Nothing was changed. To install it anyway: %s", style.Capital(what), current, anyway),
			fmt.Sprintf("%s, which is older than this layerdeck %s. Nothing was changed. To install it anyway: %s", what, current, anyway))
		return boolCode(f.to != "")
	case f.check:
		get := installCommand(f, m.Version)
		v.out.Line(style.Warn, fmt.Sprintf("%s is available, this is %s. Install it with: %s", m.Version, current, get),
			fmt.Sprintf("layerdeck %s is available (this is %s). Install it with: %s", m.Version, current, get))
		untestedNotice(v.out, m)
		return 0
	}
	if f.to != "" {
		v.say(style.Good, "Found release "+m.Version, "")
	} else {
		v.say(style.Good, fmt.Sprintf("Found %s on the %s channel", m.Version, channel), "")
	}
	exe := hint.Program()
	in := update.Installer{Exe: exe, GOOS: updateGOOS, GOARCH: updateGOARCH, Aside: updateAside}
	if v.live {
		in.Progress = v
		v.start("Getting ready to download " + m.Version)
	}
	if err := in.Install(ctx, src, m); err != nil {
		var managed *update.ManagedError
		if errors.As(err, &managed) {
			v.fail("layerdeck update: ", fmt.Sprintf("%s is available, but %v", m.Version, err), "", out.Fix{})
			return 1
		}
		var partial *update.PartialError
		if errors.As(err, &partial) {
			finish := hint.Command("update", "--to", m.Version)
			v.fail("layerdeck update: ", fmt.Sprintf("the update to %s is half done: %v. The running daemon was not restarted", m.Version, err), "",
				out.Try("After the renames, finish it with", finish))
			return 1
		}
		again := installCommand(f, m.Version)
		if interrupted(ctx) {
			v.fail("layerdeck update: ", fmt.Sprintf("stopped. This layerdeck %s is unchanged", current), "", out.Try("Update later with", again))
			return 1
		}
		v.fail("layerdeck update: ", fmt.Sprintf("%v. This layerdeck %s is unchanged", err, current), "", out.Try("Try again with", again))
		return 1
	}
	logx.Infof("updated %s from %s to %s", exe, current, m.Version)
	v.say(style.Good, fmt.Sprintf("Replaced %s with %s", current, m.Version), fmt.Sprintf("updated %s from %s to %s", exe, current, m.Version))
	if note := update.UntestedNotice(m.Tested, updateGOOS); note != "" {
		v.say(style.Info, note, note)
	}
	return restartRunningDaemon(ctx, exe, m.Version, v)
}

// checkChannels is update --check without --to: it reads the other
// channel too, saves both for the Updates lines, and prints those lines,
// the words of the status screen, status and doctor. It exits 1 only when
// the channel asked about could not be read; one with no release yet is
// not a failure.
func checkChannels(ctx context.Context, cfg config.Config, src *update.Source, site, asked string,
	looks update.Looks, m release.Manifest, err error, v *updateView, stdout, stderr io.Writer) int {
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
	v.clear() // the spinner was only for the wait: then the lines
	updatesReport(v.out, version.Version, r, true)
	var none *update.NoReleaseError
	switch {
	case errors.As(err, &none):
		return 0
	case err != nil:
		v.errOut.Error("layerdeck update: ", err.Error(), out.Fix{})
		return 1
	}
	if update.Compare(m.Version, version.Version) > 0 {
		untestedNotice(v.out, m)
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
func saveChannel(cfg config.Config, channel string, e *out.Out) {
	if cfg.UpdateChannel == channel {
		return
	}
	err := config.Update(func(c *config.Config) (bool, error) {
		c.UpdateChannel = channel
		return true, nil
	})
	if err != nil {
		line := config.Line("update_channel", channel)
		e.Line(style.Warn, fmt.Sprintf("The channel is not saved (%v). To keep it, put this line in the config: %s", err, line),
			fmt.Sprintf("layerdeck update: the channel is not saved (%v). To keep it, put this line in the config: %s", err, line))
	}
}

// untestedNotice is the sentence for a platform not yet tested on a real
// machine, from the manifest's tested list.
func untestedNotice(o *out.Out, m release.Manifest) {
	if note := update.UntestedNotice(m.Tested, updateGOOS); note != "" {
		o.Info(note)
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
// what that one is, so it ends with a warning that says so.
func restartRunningDaemon(ctx context.Context, exe, want string, v *updateView) int {
	dial, path := netx.Dial(), control.Path()
	v.start("Asking the daemon to start again with " + want)
	before, err := control.GetStatus(ctx, dial, path, control.CallTimeout)
	switch {
	case errors.Is(err, control.ErrNoDaemon):
		v.say(style.Info, "No daemon runs, so there was nothing to restart", "")
		return 0
	case err != nil:
		restart := hint.Command("service", "restart")
		v.fail("", fmt.Sprintf("the running daemon did not answer (%v), so it still runs the old version", err), "", out.Try("Restart it with", restart))
		return 1
	case before.Executable != "" && !status.SameBinary(before.Executable, exe):
		defer hint.SetProgram(before.Executable)()
		other := hint.Command("update")
		how := "Update that binary with: " + other
		if why := update.Managed(before.Executable); why != "" {
			how = style.Capital(why) // a package manager's: update it there
		}
		v.warn(fmt.Sprintf("The daemon runs %s, not %s, so it still runs %s. %s", before.Executable, exe, before.Version, how),
			fmt.Sprintf("the running daemon runs %s, not %s, so it was not restarted. Update that binary with: %s", before.Executable, exe, other))
		return 0
	}
	who := "the daemon"
	if v.live && updateServiceRuns(ctx) {
		who = "the background service"
	}
	v.text("Restarting " + who)
	info, err := control.Restart(ctx, dial, path, control.CallTimeout)
	if err != nil {
		restart := hint.Command("service", "restart")
		v.fail("", fmt.Sprintf("the running daemon still runs %s (%v)", before.Version, err),
			fmt.Sprintf("the running daemon still runs the old version (%v)", err), out.Try("Restart it with", restart))
		return 1
	}
	wait := time.Duration(info.WaitSeconds) * time.Second
	if !info.Now {
		if v.live {
			v.text(fmt.Sprintf("Restarting %s once no print event waits in memory and the outbox is not sending, within %s", who, wait))
		} else {
			fmt.Fprintf(v.stdout, "the daemon restarts once no print event waits in memory and the outbox is not sending, within %s...\n", wait)
		}
	}
	deadline := timeNow().Add(wait + restartGrace)
	for {
		st, err := control.GetStatus(ctx, dial, path, control.CallTimeout)
		switch {
		case err == nil && st.RunID != before.RunID && st.Version == want:
			v.say(style.Good, fmt.Sprintf("Restarted %s, now %s", who, want),
				fmt.Sprintf("the daemon runs %s now. See it with: %s", want, hint.Command("status")))
			return 0
		case err == nil && st.RunID != before.RunID:
			restart := hint.Command("service", "restart")
			v.fail("", fmt.Sprintf("the daemon started again but runs %s, not %s", st.Version, want), "", out.Try("Restart it with", restart))
			return 1
		case ctx.Err() != nil:
			v.fail("", fmt.Sprintf("stopped waiting. The daemon may still run %s", before.Version), "", out.Try("See it with", hint.Command("status")))
			return 1
		case !timeNow().Before(deadline):
			what := "it still runs " + before.Version
			if err != nil {
				what = fmt.Sprintf("it does not answer (%v)", err)
			}
			see, restart := hint.Command("status"), hint.Command("service", "restart")
			v.fail("", fmt.Sprintf("the daemon has not started again with %s within %s: %s", want, wait+restartGrace, what), "",
				out.Try("See it with: "+see+", or restart it with", restart))
			return 1
		}
		pause(ctx, restartPoll)
	}
}

// updateServiceRuns is whether a background service runs the daemon, for
// the words of the live line; a test replaces it.
var updateServiceRuns = func(ctx context.Context) bool { return serviceStatus(ctx).Running }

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
		lines(stderr).Line(style.Info, "Updated. When no service runs it, start it again with: "+hint.Command("run"),
			"layerdeck run: updated. When no service runs it, start it again with: "+hint.Command("run"))
		return launch.RestartExitCode
	}
	logx.Infof("starting the updated %s in place of this daemon", exe)
	err := execSelf(exe, args, environ)
	logx.Errorf("could not start the updated %s (%v); start it again with: %s", exe, err, hint.Command("run"))
	lines(stderr).Error("layerdeck run: ", fmt.Sprintf("could not start the updated %s (%v)", exe, err), out.Try("Start it again with", hint.Command("run")))
	return 1
}
