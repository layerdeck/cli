package main

import (
	"context"
	"fmt"
	"io"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const verifyUsage = `usage: layerdeck verify

Checks that this binary is the release it says it is: its SHA-256 against
the signed manifest of its own version, from its channel on the website
(the signature is checked with the release key built into this binary).
On Windows it checks layerdeck-bg.exe beside it too. When the channel
already serves a newer version, its manifest no longer names this one, and
verify says so. Changes nothing. Exit 0 when it matches, 1 otherwise.
`

// runVerify is layerdeck verify.
func runVerify(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(stdout, verifyUsage)
			return 0
		}
		usageError(stderr, "layerdeck verify: ", fmt.Sprintf("unknown argument %q", args[0]), verifyUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	o := lines(stdout)
	// failed is a FAILED: line on stdout (install.ps1 shows verify's output
	// as it is), with the fix on a Try line in a terminal.
	failed := func(msg string, fix out.Fix) int {
		plain := "FAILED: " + msg
		if fix.Text != "" {
			plain += ". " + fix.Plain()
		}
		o.Line(style.Bad, msg, plain)
		if o.IsStyled() {
			o.Try(fix)
		}
		return 1
	}
	current := version.Version
	channel, err := release.Channel(current)
	if err != nil {
		return failed(fmt.Sprintf("this layerdeck is a build of version %q, not a release, so no signed manifest names it", current), out.Fix{})
	}
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return failed(err.Error(), out.Fix{})
	}
	site, err := update.Site(cfg)
	if err != nil {
		return failed(err.Error(), out.Fix{})
	}
	m, err := updateSource(site).Manifest(ctx, channel)
	if err != nil {
		return failed(err.Error(), out.Fix{})
	}
	if m.Version != current {
		return failed(fmt.Sprintf("the %s channel now serves %s, not this layerdeck's %s, so this binary cannot be checked against a signed manifest",
			channel, m.Version, current), out.Try("Update it with", hint.Command("update")))
	}
	targets, err := update.Targets(hint.Program(), updateGOOS, updateGOARCH)
	if err != nil {
		return failed(err.Error(), out.Fix{})
	}
	bad := false
	for _, v := range update.Verify(targets, m) {
		switch {
		case v.Err != nil:
			bad = true
			failed(fmt.Sprintf("%s: %v", v.Path, v.Err), out.Fix{})
		case !v.OK():
			bad = true
			failed(fmt.Sprintf("%s is not the released %s: its SHA-256 is %s, the signed manifest of %s says %s", v.Path, v.Asset, v.SHA256, m.Version, v.Want),
				out.Try("Install the release again with", hint.Command("update", "--to", m.Version)))
		default:
			text := fmt.Sprintf("%s is the released %s of layerdeck %s (SHA-256 %s)", v.Path, v.Asset, m.Version, v.SHA256)
			o.Line(style.Good, text, "ok: "+text)
		}
	}
	if bad {
		return 1
	}
	return 0
}
