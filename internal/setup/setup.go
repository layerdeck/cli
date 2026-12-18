// Package setup is `layerdeck init`, the setup wizard: the server and the
// account, the printers on this network, the background service, the
// slicer hook, updates, then a summary that applies every choice with a
// result per step. Each step can be skipped and done again; running init
// again starts from the current settings. It runs as a Bubble Tea screen
// in a terminal (Model) and headless with flags (Headless), and both run
// the same steps through Deps, so tests stand in for the server, the
// printers, the daemon and the service manager.
//
// Nothing it shows or logs holds a token or an access code: an access
// code typed in is drawn as dots, a line to put in a read-only config
// names the key only, and the summary says "set" or "not set".
package setup

import (
	"context"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/style"
)

// The steps, in order.
const (
	StepAccount = iota
	StepPrinters
	StepBackground
	StepSlicer
	StepUpdates
	StepApply
)

// StepNames are the steps as the wizard's bar shows them; StepIDs as
// --skip names them (Apply cannot be skipped).
var (
	StepNames = []string{"Account", "Printers", "Background", "Slicer", "Updates", "Apply"}
	StepIDs   = []string{"account", "printers", "background", "slicer", "updates"}
)

// DiscoverFor is how long init listens for printers announcing
// themselves.
const DiscoverFor = 5 * time.Second

// Prober is what the printers step asks a printer, sending nothing secret
// until a certificate is trusted: bambu.Driver.
type Prober interface {
	// Ports is the MQTT and the FTPS port.
	Ports() (mqtt, ftps string)
	// Reach says whether anything answers on port.
	Reach(ctx context.Context, address, port string) error
	// Presented is the fingerprint of the certificate on port.
	Presented(ctx context.Context, address, serial, port string) (string, error)
	// VerifyCA checks the certificate on port against caFile as a
	// session does (signed by it, serial as its name), sending nothing;
	// the error wraps driver.ErrCAFile or driver.ErrWrongPrinter.
	VerifyCA(ctx context.Context, address, serial, port, caFile string) error
	// Checks is the driver's own: reachable, the certificate against the
	// pin, the access code.
	Checks(ctx context.Context, p driver.Printer) []driver.Check
}

// Remote is one printer of the account (GET /v1/bridge/printers), as
// account.Fetch reads it: Bambu says whether this client drives it.
type Remote = account.Remote

// Slicer is a slicer found on this computer: its name, where it keeps its
// settings, the menu where the post-processing line goes, and how many of
// its presets hold a layerdeck line already.
type Slicer struct {
	Name, Dir, Menu string
	Hooked          int
}

// Deps is everything init reads and does.
type Deps struct {
	// GOOS is the platform; Tested the platforms tested on a real
	// machine; Version this binary's.
	GOOS    string
	Tested  []string
	Version string

	// Config is the config, read only; ReadOnly says why it must not be
	// written; Update changes it under its lock.
	Config   func() (config.Config, error)
	ReadOnly func() string
	Update   func(change func(c *config.Config) (bool, error)) error

	// Account reads GET /v1/bridge/me (and keeps it for the status
	// screen).
	Account func(ctx context.Context, server, token string) (me.Account, error)
	// StartLink asks the server for a link code and returns it with the
	// page to approve it on; Claim asks once whether it was approved, and
	// saves the token when it was.
	StartLink func(ctx context.Context, cfg *config.Config) (config.PendingLink, string, error)
	Claim     func(ctx context.Context, cfg *config.Config, p config.PendingLink) (string, error)
	// LinkServer links this computer to another server, as `layerdeck
	// link --server` does (headless; the screen hands the terminal to
	// that command instead).
	LinkServer func(ctx context.Context, server string) error
	// LinkToken is an optional pre-approved one-time link token from
	// LAYERDECK_LINK_TOKEN ("<code>.<claim_secret>"), claimed once on
	// startup so setup skips the browser approval round-trip.
	LinkToken string
	// Server is an optional --server override for LinkToken in interactive mode.
	Server string
	// Site is an optional LAYERDECK_SITE origin remembered when LinkToken succeeds.
	Site string
	// Printers is the account's printers.
	Printers func(ctx context.Context, server, token string) ([]Remote, error)
	// Discover listens for printers announcing themselves.
	Discover func(ctx context.Context, wait time.Duration) ([]driver.Found, error)
	Prober   Prober
	// Pause asks a running daemon to stop following a printer while init
	// probes it, and returns what ends the pause; a daemon that did not
	// step aside is the error (the probe goes on).
	Pause func(ctx context.Context, serial string) (release func(), err error)

	// Service is the background service as its manager reports it;
	// Install installs it (nil: no service manager here), with lingering
	// on Linux when linger, and returns what it said.
	Service func(ctx context.Context) control.Service
	Install func(ctx context.Context, linger bool) (string, error)
	// Daemon is a running daemon's status; an error wrapping
	// control.ErrNoDaemon when none runs. Reload asks it to read the
	// config now.
	Daemon func(ctx context.Context) (control.Status, error)
	Reload func(ctx context.Context) error

	// Slicers finds the slicers on this computer.
	Slicers func() []Slicer
	// Command is a command for a person to type (hint.Command); Argv the
	// same as words to run.
	Command func(words ...string) string
	Argv    func(words ...string) []string
	// Exec runs a layerdeck command with the terminal handed over (link
	// --server); nil runs Argv's program.
	Exec func(words []string) tea.Cmd
	// Open opens an address in a browser and says whether it could
	// (never over SSH).
	Open func(url string) bool

	// Now is the clock; Sleep waits, or returns ctx's error.
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

func (d *Deps) defaults() {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Sleep == nil {
		d.Sleep = func(ctx context.Context, wait time.Duration) error {
			t := time.NewTimer(wait)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if d.Pause == nil {
		d.Pause = func(context.Context, string) (func(), error) { return func() {}, nil }
	}
}

// Check is one finding or result: what it is about, how it came out,
// what was found, and the fix when it is not good. Lines are lines to
// show as they are (a command, a config line).
type Check struct {
	Name   string
	Level  style.Level
	Detail string
	Fix    string
	Lines  []string
}

// Failed says whether any check failed.
func Failed(checks []Check) bool {
	for _, c := range checks {
		if c.Level == style.Bad {
			return true
		}
	}
	return false
}
