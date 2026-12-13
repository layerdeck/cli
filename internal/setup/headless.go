package setup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/style"
)

// Usage is layerdeck init's help.
const Usage = `usage: layerdeck init [--non-interactive] [flags]

Sets this computer up: the account, the printers on this network, the
background service, the slicer hook and updates, then applies it all with
a result per step. In a terminal it asks; with --non-interactive, or with
no terminal, the flags decide. Running it again starts from the current
settings, so it also repairs a setup.

  --non-interactive        ask nothing, even in a terminal
  --skip STEPS             leave these as they are: account, printers,
                           background, slicer, updates (comma-separated)
  --server URL             link to this server (a self-hosted one)
  --link-wait SECONDS      how long to wait for the link's approval (600)
  --printer SERIAL[=ADDR]  set up this printer of your account (repeat it);
                           default: every one with a known address
  --access-code-file SERIAL=FILE
                           the printer's access code is in FILE; the
                           config names the file, so keep it
  --trust-cert SERIAL=SHA256
                           trust this certificate of the printer (as shown
                           by a run without it); a changed one needs --repin
  --repin                  the printer was replaced or reset: trust its new
                           certificate named by --trust-cert
  --no-service             do not install the background service
  --linger                 Linux: keep the daemon running while logged out
  --auto-update            turn auto-update on (off unless given)
  --channel stable|pre-release
  --wait-test SECONDS      wait this long for a Test from the website (0)
`

// Options are init's flags.
type Options struct {
	Interactive bool
	Skip        [StepApply]bool
	Server      string
	LinkWait    time.Duration
	// Printers are the serials to set up, with an address or "".
	Printers  map[string]string
	CodeFiles map[string]string
	Trust     map[string][]string
	Repin     bool
	NoService bool
	Linger    bool
	Auto      bool
	Channel   string
	WaitTest  time.Duration
}

// ParseArgs reads init's arguments. Interactive is true unless
// --non-interactive was given; help is true for -h or --help.
func ParseArgs(args []string) (o Options, help bool, err error) {
	o.Interactive = true
	o.LinkWait = 10 * time.Minute
	o.Printers, o.CodeFiles, o.Trust = map[string]string{}, map[string]string{}, map[string][]string{}
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		takes := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
				return "", fmt.Errorf("%s needs a value", name)
			}
			i++
			return args[i], nil
		}
		pair := func() (string, string, error) {
			v, err := takes()
			if err != nil {
				return "", "", err
			}
			k, rest, ok := strings.Cut(v, "=")
			if !ok || k == "" || rest == "" {
				return "", "", fmt.Errorf("%s takes SERIAL=VALUE, not %q", name, v)
			}
			return strings.TrimSpace(k), strings.TrimSpace(rest), nil
		}
		seconds := func() (time.Duration, error) {
			v, err := takes()
			if err != nil {
				return 0, err
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 3600 {
				return 0, fmt.Errorf("%s takes a whole number of seconds from 0 to 3600, not %q", name, v)
			}
			return time.Duration(n) * time.Second, nil
		}
		switch name {
		case "-h", "--help":
			return o, true, nil
		case "--non-interactive":
			o.Interactive = false
		case "--repin":
			o.Repin = true
		case "--no-service":
			o.NoService = true
		case "--linger":
			o.Linger = true
		case "--auto-update":
			o.Auto = true
		case "--skip":
			v, err := takes()
			if err != nil {
				return o, false, err
			}
			for _, s := range strings.Split(v, ",") {
				i := slices.Index(StepIDs, strings.TrimSpace(s))
				if i < 0 {
					return o, false, fmt.Errorf("--skip takes %s, not %q", strings.Join(StepIDs, ", "), s)
				}
				o.Skip[i] = true
			}
		case "--server":
			v, err := takes()
			if err != nil {
				return o, false, err
			}
			if _, err := api.ParseServer(v); err != nil {
				return o, false, fmt.Errorf("--server %s cannot be used: %w", api.Shown(v), err)
			}
			o.Server = v
		case "--link-wait":
			if o.LinkWait, err = seconds(); err != nil {
				return o, false, err
			}
		case "--wait-test":
			if o.WaitTest, err = seconds(); err != nil {
				return o, false, err
			}
		case "--channel":
			v, err := takes()
			if err != nil {
				return o, false, err
			}
			if v != "stable" && v != "pre-release" {
				return o, false, fmt.Errorf("--channel takes stable or pre-release, not %q", v)
			}
			o.Channel = v
		case "--printer":
			v, err := takes()
			if err != nil {
				return o, false, err
			}
			serial, addr, _ := strings.Cut(v, "=")
			if !serialShape.MatchString(serial) || (addr != "" && !validAddress(addr)) {
				return o, false, fmt.Errorf("--printer takes SERIAL or SERIAL=ADDRESS, not %q", v)
			}
			o.Printers[strings.ToUpper(serial)] = addr
		case "--access-code-file":
			k, v, err := pair()
			if err != nil {
				return o, false, err
			}
			o.CodeFiles[strings.ToUpper(k)] = v
		case "--trust-cert":
			k, v, err := pair()
			if err != nil {
				return o, false, err
			}
			o.Trust[strings.ToUpper(k)] = append(o.Trust[strings.ToUpper(k)], strings.ToLower(v))
		case "--access-code", "--token":
			return o, false, fmt.Errorf("%s is not taken on the command line, where other users can read it; use --access-code-file, or link", name)
		default:
			return o, false, fmt.Errorf("unknown argument %q", args[i])
		}
	}
	return o, false, nil
}

// Headless runs every step from the flags, writing what it does to out,
// and returns 0, or 1 when a step failed.
func Headless(ctx context.Context, d Deps, o Options, out io.Writer, w Waits) int {
	d.defaults()
	st := Load(d)
	st.Skip = o.Skip
	st.Updates.Auto = o.Auto
	if o.Channel != "" {
		st.Updates.Channel = o.Channel
	}
	st.Background.Install, st.Background.Linger = !o.NoService, o.Linger
	if d.Service != nil {
		st.Background.Status = d.Service(ctx)
	}
	failed := false
	say := func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }
	show := func(checks []Check) {
		for _, c := range checks {
			say("  %-4s  %-16s %s", word(c.Level), c.Name, c.Detail)
			if c.Fix != "" {
				say("  %-4s  %-16s fix: %s", "", "", c.Fix)
			}
			for _, l := range c.Lines {
				say("  %-4s  %-16s   %s", "", "", l)
			}
			if c.Level == style.Bad {
				failed = true
			}
		}
	}
	if notice := screen.Untested(d.GOOS, d.Tested); notice != "" {
		say("note: %s", notice)
	}

	say("1. Account")
	switch {
	case st.Skip[StepAccount]:
		say("  skipped")
	default:
		st = headlessAccount(ctx, d, o, st, say, show)
	}

	say("2. Printers")
	switch {
	case st.Skip[StepPrinters]:
		say("  skipped")
	case st.token() == "":
		say("  skipped: this computer is not linked, so its printers cannot be read")
		st.Skip[StepPrinters] = true
	default:
		st.Printers = Look(ctx, d, st)
		headlessPrinters(ctx, d, o, &st, say, show)
	}

	say("3. Background")
	switch {
	case st.Skip[StepBackground]:
		say("  skipped")
	case !st.Background.Install:
		say("  the service is not installed (--no-service)")
	default:
		say("  the service is installed on apply")
	}

	say("4. Slicer")
	if !st.Skip[StepSlicer] {
		say("  Put this line in the slicer's post-processing scripts; Layerdeck never changes slicer files:")
		say("    %s", d.Command())
		slicers := []Slicer{}
		if d.Slicers != nil {
			slicers = d.Slicers()
		}
		for _, s := range slicers {
			say("  %s: %s (the line is in %d of its presets)", s.Name, s.Menu, s.Hooked)
		}
		if len(slicers) == 0 {
			for _, k := range slicerKinds {
				say("  %s: %s", k.name, k.menu)
			}
		}
	} else {
		say("  skipped")
	}

	say("5. Updates")
	if st.Skip[StepUpdates] {
		say("  skipped")
	} else {
		auto := "off"
		if st.Updates.Auto {
			auto = "on"
		}
		say("  auto-update %s · %s channel", auto, st.Updates.Channel)
	}

	say("6. Apply")
	w.Test = o.WaitTest
	if o.WaitTest > 0 {
		say("  press Test on %s within %s", st.TestPage(), o.WaitTest)
	}
	for _, step := range Steps(d, st, w) {
		show(step.Run(ctx))
	}
	if failed {
		return 1
	}
	return 0
}

func word(l style.Level) string {
	switch l {
	case style.Good:
		return "ok"
	case style.Warn:
		return "warn"
	case style.Bad:
		return "fail"
	}
	return "note"
}

func headlessAccount(ctx context.Context, d Deps, o Options, st State, say func(string, ...any), show func([]Check)) State {
	if o.Server != "" && !api.SameServer(o.Server, st.Cfg.ServerOrDefault()) {
		if d.LinkServer == nil {
			show([]Check{{Name: "Server", Level: style.Bad, Detail: "cannot change the server here", Fix: "run: " + d.Command("link", "--server", o.Server)}})
			return st
		}
		if err := d.LinkServer(ctx, o.Server); err != nil {
			show([]Check{{Name: "Server", Level: style.Bad, Detail: err.Error()}})
		}
		st2 := Load(d)
		st2.Skip, st2.Updates, st2.Background = st.Skip, st.Updates, st.Background
		st = st2
	}
	st.Account = CheckAccount(ctx, d, st)
	a := st.Account
	switch {
	case a.Linked():
		show([]Check{{Name: "Account", Level: style.Good, Detail: a.Me.Text() + " on " + api.Shown(st.Cfg.ServerOrDefault())}})
		return st
	case a.TokenErr != "":
		show([]Check{{Name: "Account", Level: style.Bad, Detail: a.TokenErr}})
		return st
	case a.Err != "" && a.TokenSet:
		show([]Check{{Name: "Account", Level: style.Warn, Detail: "linked, but not checked: " + a.Err}})
		return st
	case a.Rejected:
		say("  The server rejected this computer's token (revoked?); linking it again.")
	}
	if why := st.canTakeToken(d.Command); why != "" {
		show([]Check{{Name: "Account", Level: style.Bad, Detail: why}})
		return st
	}
	cfg := st.Cfg
	cfg.PendingLink = nil
	deadline := d.Now().Add(o.LinkWait)
	for {
		p, url, err := d.StartLink(ctx, &cfg)
		if err != nil {
			show([]Check{{Name: "Account", Level: style.Bad, Detail: "Could not start a link: " + reason(err) + ".", Fix: "Try again with: " + d.Command("init")}})
			return st
		}
		say("  Approve this computer: open %s where you are signed in to Layerdeck, and check that it shows the code %s.", url, p.Code)
		say("  Waiting up to %s.", o.LinkWait.Round(time.Second))
		for {
			token, err := d.Claim(ctx, &cfg, p)
			var he *api.HTTPError
			switch {
			case errors.As(err, &he) && (he.Status == 404 || he.Status == 410):
				say("  The code expired; here is a new one.")
				cfg.PendingLink = nil
			case err != nil && (!errors.As(err, &he) || he.Status != 429):
				show([]Check{{Name: "Account", Level: style.Bad, Detail: "Linking failed: " + reason(err) + ".", Fix: "Try again with: " + d.Command("init")}})
				return st
			case token != "":
				st2 := Load(d)
				st2.Skip, st2.Updates, st2.Background = st.Skip, st.Updates, st.Background
				st = st2
				st.Account = CheckAccount(ctx, d, st)
				detail := "linked"
				if st.Account.Linked() {
					detail = st.Account.Me.Text()
				}
				show([]Check{{Name: "Account", Level: style.Good, Detail: detail}})
				return st
			}
			if cfg.PendingLink == nil {
				break
			}
			if !d.Now().Before(deadline) || d.Sleep(ctx, ClaimEvery) != nil {
				show([]Check{{Name: "Account", Level: style.Bad, Detail: "Not approved in time.",
					Fix: "Approve the code, then run: " + d.Command("init")}})
				return st
			}
		}
	}
}

func headlessPrinters(ctx context.Context, d Deps, o Options, st *State, say func(string, ...any), show func([]Check)) {
	ps := &st.Printers
	for _, e := range []string{ps.RemoteErr, ps.FoundErr} {
		if e != "" {
			show([]Check{{Name: "Printers", Level: style.Warn, Detail: e}})
		}
	}
	for i := range ps.Rows {
		p := &ps.Rows[i]
		key := strings.ToUpper(p.Serial)
		if len(o.Printers) > 0 {
			addr, named := o.Printers[key]
			p.Chosen = named && p.OnAccount && p.Supported
			if named && addr != "" {
				p.Address = addr
			}
		}
		if f, ok := o.CodeFiles[key]; ok {
			p.CodeFile = f
		}
		switch {
		case !p.OnAccount && p.Supported:
			say("  %s (%s) is on this network but not on your account; add it at %s", p.Label(), p.Serial, st.sitePage("/workshop/printers", "Printers"))
			continue
		case !p.Supported:
			say("  %s is not followed by this client (%s)", p.Label(), p.Family)
			continue
		case !p.Chosen && p.Address == "":
			say("  %s (%s): no address known; give it with --printer %s=ADDRESS", p.Label(), p.Serial, p.Serial)
			continue
		case !p.Chosen:
			say("  %s (%s): not chosen", p.Label(), p.Serial)
			continue
		}
		say("  %s (%s) at %s", p.Label(), p.Serial, p.Address)
		in := Inspect(ctx, d, *p)
		p.Inspection = &in
		mqtt, ftps := p.Trusts()
		named := o.Trust[key]
		trusts := func(t Trust, cert string) bool {
			return (t == TrustNew || (o.Repin && t == TrustChanged)) && slices.Contains(named, strings.ToLower(cert))
		}
		if trusts(mqtt, in.MQTTCert) {
			p.NewPin = in.MQTTCert
		}
		if trusts(ftps, in.FTPSCert) && !strings.EqualFold(in.FTPSCert, p.Pin()) {
			p.NewFTPSPin = in.FTPSCert
		}
		p.Checks = Verify(ctx, d, *p, d.Command)
		mqtt, ftps = p.Trusts()
		for j, c := range p.Checks {
			cert, t := in.MQTTCert, mqtt
			switch c.Name {
			case "Certificate":
			case "FTPS cert":
				cert, t = in.FTPSCert, ftps
			default:
				continue
			}
			if t != TrustNew && t != TrustChanged {
				continue // trusted, not answered, or refused by the CA file: a pin does not help
			}
			words := []string{"init", "--non-interactive", "--printer", p.Serial, "--trust-cert", p.Serial + "=" + cert}
			if t == TrustChanged {
				words = append(words, "--repin")
			}
			p.Checks[j].Fix += " Then run: " + d.Command(words...)
		}
		show(p.Checks)
	}
}
