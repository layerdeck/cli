package main

import (
	"context"
	"fmt"
	"io"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/release"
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
		fmt.Fprintf(stderr, "layerdeck verify: unknown argument %q\n%s", args[0], verifyUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	current := version.Version
	channel, err := release.Channel(current)
	if err != nil {
		fmt.Fprintf(stdout, "FAILED: this layerdeck is a build of version %q, not a release, so no signed manifest names it\n", current)
		return 1
	}
	cfg, err := config.LoadReadOnly()
	if err != nil {
		fmt.Fprintf(stdout, "FAILED: %v\n", err)
		return 1
	}
	site, err := update.Site(cfg)
	if err != nil {
		fmt.Fprintf(stdout, "FAILED: %v\n", err)
		return 1
	}
	m, err := updateSource(site).Manifest(ctx, channel)
	if err != nil {
		fmt.Fprintf(stdout, "FAILED: %v\n", err)
		return 1
	}
	if m.Version != current {
		fmt.Fprintf(stdout, "FAILED: the %s channel now serves %s, not this layerdeck's %s, so this binary cannot be checked against a signed manifest; update it with: %s\n",
			channel, m.Version, current, hint.Command("update"))
		return 1
	}
	targets, err := update.Targets(hint.Program(), updateGOOS, updateGOARCH)
	if err != nil {
		fmt.Fprintf(stdout, "FAILED: %v\n", err)
		return 1
	}
	failed := false
	for _, v := range update.Verify(targets, m) {
		switch {
		case v.Err != nil:
			failed = true
			fmt.Fprintf(stdout, "FAILED: %s: %v\n", v.Path, v.Err)
		case !v.OK():
			failed = true
			fmt.Fprintf(stdout, "FAILED: %s is not the released %s: its SHA-256 is %s, the signed manifest of %s says %s; install the release again with: %s\n",
				v.Path, v.Asset, v.SHA256, m.Version, v.Want, hint.Command("update", "--to", m.Version))
		default:
			fmt.Fprintf(stdout, "ok: %s is the released %s of layerdeck %s (SHA-256 %s)\n", v.Path, v.Asset, m.Version, v.SHA256)
		}
	}
	if failed {
		return 1
	}
	return 0
}
