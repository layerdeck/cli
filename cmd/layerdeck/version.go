package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const versionUsage = `usage: layerdeck version [-v] [--short] [--offline] [--json]

Prints this version. In a terminal it also says, for each channel, whether
a newer release is out, in the words of status and update --check. The
website is asked only when the last look is 5 minutes old, and for at most
3 seconds. When it does not answer, the last answer is shown with when it
was read.

When the output is not a terminal (a pipe, a file, a script), only the
version is printed, on one line, as before.

  -v         add the commit and the build date
  --short    only the version, in a terminal too
  --offline  do not ask the website, show the last answer
  --json     the version and each channel's newest release, for scripts
`

// The bound on version's look at the channels, and whether its output is
// a terminal; tests replace them.
var (
	versionLookLimit = 3 * time.Second
	versionTerminal  = func(w io.Writer) bool { return style.For(w, os.Getenv).IsTerminal() }
)

type versionFlags struct {
	verbose, short, offline, asJSON bool
}

// versionJSON is version --json.
type versionJSON struct {
	Version         string           `json:"version"`
	Commit          string           `json:"commit"`
	Date            string           `json:"date"`
	Channel         string           `json:"channel"`
	Site            string           `json:"site,omitempty"`
	UpdateAvailable bool             `json:"update_available"`
	Channels        []versionChannel `json:"channels"`
}

// versionChannel is one channel's last look, and its line's text.
type versionChannel struct {
	control.ChannelRelease
	Text string `json:"text"`
}

// runVersion is layerdeck version, and --version.
func runVersion(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	var f versionFlags
	for _, a := range args {
		switch a {
		case "-v":
			f.verbose = true
		case "--short":
			f.short = true
		case "--offline":
			f.offline = true
		case "--json":
			f.asJSON = true
		case "-h", "--help":
			fmt.Fprint(stdout, versionUsage)
			return 0
		default:
			usageError(stderr, "layerdeck version: ", fmt.Sprintf("unknown argument %q", a), versionUsage)
			return 2
		}
	}
	if f.asJSON && f.short {
		usageError(stderr, "layerdeck version: ", "--json and --short do not go together", versionUsage)
		return 2
	}
	commit, date := version.Build()
	line := version.Version
	if f.verbose {
		line = fmt.Sprintf("%s (commit %s, %s)", version.Version, commit, date)
	}
	// Scripts read this line (install.sh and install.ps1 among them): a
	// pipe or a file gets it alone, as before.
	if !f.asJSON && (f.short || !versionTerminal(stdout)) {
		fmt.Fprintln(stdout, line)
		return 0
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	r, st := versionReport(ctx, f.offline)
	if f.asJSON {
		return printVersionJSON(stdout, stderr, r, st, commit, date)
	}
	updatesReport(lines(stdout), line, r, false)
	return 0
}

// versionReport is the Updates lines for this binary: from a fresh look
// when the last one is update.LookFor old (unless offline), else from the
// last one. A look that fails keeps the last answer, with when it was read.
func versionReport(ctx context.Context, offline bool) (update.Report, control.UpdateStatus) {
	daemon := make(chan bool, 1)
	go func() {
		ds, err := control.GetStatus(ctx, netx.Dial(), control.Path(), control.CallTimeout)
		daemon <- err == nil && ds.Daemon == control.Running
	}()
	cfg, _ := config.LoadReadOnly()
	st := update.StatusOf(cfg, version.Version)
	if !offline {
		if l, c, ok := lookReleasesWithin(ctx, versionLookLimit, false, true); ok {
			st = update.Shown(st, c, l)
		}
	}
	r := update.Describe(update.Facts{Status: st, Current: version.Version, Daemon: <-daemon, Now: timeNow()})
	return r, st
}

func printVersionJSON(stdout, stderr io.Writer, r update.Report, st control.UpdateStatus, commit, date string) int {
	doc := versionJSON{Version: version.Version, Commit: commit, Date: date, Channel: st.Channel, Site: st.Site,
		Channels: []versionChannel{}}
	looks := update.Looks{Site: st.Site, Channels: st.Channels}
	for _, l := range r.Lines {
		c, _ := looks.Of(l.Channel)
		doc.Channels = append(doc.Channels, versionChannel{ChannelRelease: c, Text: l.Text})
		if l.Channel == st.Channel && c.Latest != "" && update.Compare(c.Latest, version.Version) > 0 {
			doc.UpdateAvailable = true
		}
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		lines(stderr).Error("layerdeck version: ", err.Error(), out.Fix{})
		return 1
	}
	return 0
}
