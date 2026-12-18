package setup

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/style"
)

// Usage is layerdeck init's help.
const Usage = `usage: layerdeck init [--non-interactive] [flags]

Sets this computer up: the account, the printers on this network, the
background service, the slicer hook and updates, then applies it all with
a result per step. In a terminal it asks. With --non-interactive, or with
no terminal, the flags decide. Running it again starts from the current
settings, so it also repairs a setup.

  --non-interactive        ask nothing, even in a terminal
  --skip STEPS             leave these as they are: account, printers,
                           background, slicer, updates (comma-separated)
  --server URL             link to this server (a self-hosted one)
  --link-wait SECONDS      how long to wait for the link's approval (600)
  --printer SERIAL[=ADDR]  set up this printer of your account (repeat it).
                           Default: every one with a known address
  --access-code-file SERIAL=FILE
                           the printer's access code is in FILE (readable
                           by you only). The config names the file by its
                           absolute path, so keep it
  --trust-cert SERIAL=SHA256
                           trust this certificate of the printer (as shown
                           by a run without it). A changed one needs --repin
  --repin                  the printer was replaced or reset: trust its new
                           certificate named by --trust-cert
  --no-service             do not install the background service
  --linger                 Linux: keep the daemon running while logged out
  --auto-update            turn auto-update on
  --no-auto-update         turn auto-update off
  --channel stable|pre-release
  --crash-reports          send a report when a part of the client crashes
                           (the default): this version, the system, which
                           part crashed, the Go error text for a runtime
                           error, and function names with line numbers.
                           Never a token, an access code, a path, a serial
                           or file contents
  --no-crash-reports       turn crash reports off
  --remote-update          let the website start an update of this computer
                           (the default): the newest signed release of its
                           channel, as layerdeck update installs it
  --no-remote-update       only this computer starts an update
  --wait-test SECONDS      wait this long for a Test from the website (0)

A setting no flag names keeps its value in the config.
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
	// Auto is --auto-update (true) or --no-auto-update (false); nil keeps
	// the config's value.
	Auto    *bool
	Channel string
	// Crashes is --crash-reports (true) or --no-crash-reports (false);
	// nil keeps the config's value.
	Crashes *bool
	// Remote is --remote-update (true) or --no-remote-update (false);
	// nil keeps the config's value.
	Remote   *bool
	WaitTest time.Duration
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
		case "--auto-update", "--no-auto-update":
			on := name == "--auto-update"
			if o.Auto != nil && *o.Auto != on {
				return o, false, errors.New("--auto-update and --no-auto-update cannot both be given")
			}
			o.Auto = &on
		case "--crash-reports", "--no-crash-reports":
			on := name == "--crash-reports"
			if o.Crashes != nil && *o.Crashes != on {
				return o, false, errors.New("--crash-reports and --no-crash-reports cannot both be given")
			}
			o.Crashes = &on
		case "--remote-update", "--no-remote-update":
			on := name == "--remote-update"
			if o.Remote != nil && *o.Remote != on {
				return o, false, errors.New("--remote-update and --no-remote-update cannot both be given")
			}
			o.Remote = &on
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
			if v, err = absolute(v); err != nil {
				return o, false, fmt.Errorf("--access-code-file %s: %w", k, err)
			}
			o.CodeFiles[strings.ToUpper(k)] = v
		case "--trust-cert":
			k, v, err := pair()
			if err != nil {
				return o, false, err
			}
			o.Trust[strings.ToUpper(k)] = append(o.Trust[strings.ToUpper(k)], strings.ToLower(v))
		case "--access-code", "--token":
			return o, false, fmt.Errorf("%s is not taken on the command line, where other users can read it. Use --access-code-file, or link", name)
		default:
			return o, false, fmt.Errorf("unknown argument %q", args[i])
		}
	}
	return o, false, nil
}

// absolute is a file named on the command line as the config keeps it:
// relative to the current folder made absolute, "~/" kept for
// config.SecretPath.
func absolute(path string) (string, error) {
	if strings.HasPrefix(path, "~/") || (runtime.GOOS == "windows" && strings.HasPrefix(path, `~\`)) {
		return path, nil
	}
	return filepath.Abs(path)
}

// Headless runs every step from the flags, writing what it does to out,
// and returns 0, or 1 when a step failed.
func Headless(ctx context.Context, d Deps, o Options, p *out.Out, w Waits) int {
	d.defaults()
	st := Load(d)
	st.Skip = o.Skip
	st.Updates.KeepAuto, st.Updates.KeepChannel = o.Auto == nil, o.Channel == ""
	if o.Auto != nil {
		st.Updates.Auto = *o.Auto
	} else {
		st.Updates.Auto = st.Cfg.AutoUpdate != nil && *st.Cfg.AutoUpdate // as the daemon reads it
	}
	if o.Channel != "" {
		st.Updates.Channel = o.Channel
	}
	st.Updates.KeepCrashes = o.Crashes == nil
	if o.Crashes != nil {
		st.Updates.Crashes = *o.Crashes
	}
	st.Updates.KeepRemote = o.Remote == nil
	if o.Remote != nil {
		st.Updates.Remote = *o.Remote
	}
	st.Background.Install, st.Background.Linger = !o.NoService, o.Linger
	if d.Service != nil {
		st.Background.Status = d.Service(ctx)
	}
	failed := false
	// say is a line under a step; heading a step's name. In a terminal
	// a check gets its mark and its fix the doctor's look (package out).
	ps, w0 := p.Style(), p.Writer()
	say := func(format string, args ...any) {
		fmt.Fprintln(w0, out.Highlight(ps, fmt.Sprintf(format, args...)))
	}
	heading := func(text string) { p.Heading(text) }
	show := func(checks []Check) {
		for _, c := range checks {
			if p.IsStyled() {
				say("  %s %s%s", ps.Check(c.Level), ps.Bold(style.Pad(c.Name, 17)), c.Detail)
				if c.Fix != "" {
					say("    %s%s %s", strings.Repeat(" ", 17), ps.Cyan("fix"), c.Fix)
				}
				for _, l := range c.Lines {
					say("    %s%s", strings.Repeat(" ", 17), l)
				}
			} else {
				say("  %-4s  %-16s %s", word(c.Level), c.Name, c.Detail)
				if c.Fix != "" {
					say("  %-4s  %-16s fix: %s", "", "", c.Fix)
				}
				for _, l := range c.Lines {
					say("  %-4s  %-16s   %s", "", "", l)
				}
			}
			if c.Level == style.Bad {
				failed = true
			}
		}
	}
	if notice := screen.Untested(d.GOOS, d.Tested); notice != "" {
		p.Line(style.Info, notice, "note: "+notice)
	}

	heading("1. Account")
	switch {
	case st.Skip[StepAccount]:
		say("  skipped")
	default:
		st = headlessAccount(ctx, d, o, st, say, show)
	}

	heading("2. Printers")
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

	heading("3. Background")
	switch {
	case st.Skip[StepBackground]:
		say("  skipped")
	case !st.Background.Install:
		say("  the service is not installed (--no-service)")
	default:
		say("  the service is installed on apply")
	}

	heading("4. Slicer")
	if !st.Skip[StepSlicer] {
		say("  Put this line in the slicer's post-processing scripts. Layerdeck never changes slicer files:")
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

	heading("5. Updates")
	if st.Skip[StepUpdates] {
		say("  skipped")
	} else {
		auto := "off"
		if st.Updates.Auto {
			auto = "on"
		}
		kept := ""
		switch {
		case st.Updates.KeepAuto && st.Updates.KeepChannel && st.Updates.Auto:
			kept = " (as set, --no-auto-update or --channel change it)"
		case st.Updates.KeepAuto && st.Updates.KeepChannel:
			kept = " (as set, --auto-update or --channel change it)"
		}
		say("  auto-update %s, %s channel%s", auto, st.Updates.Channel, kept)
		crashes := "off"
		if st.Updates.Crashes {
			crashes = "on"
		}
		how := " (--crash-reports turns them on)"
		if st.Updates.Crashes {
			how = " (--no-crash-reports turns them off)"
		}
		say("  crash reports %s%s", crashes, how)
		if st.Updates.Remote {
			say("  remote update on, the website can start an update of this computer (--no-remote-update turns it off)")
		} else {
			say("  remote update off, only this computer starts an update (--remote-update turns it on)")
		}
	}

	heading("6. Apply")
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
	server := o.Server
	if server == "" {
		server = d.Server
	}
	triedToken := false
	claimToken := func(targetServer string) (State, bool) {
		if d.LinkToken == "" || triedToken {
			return st, false
		}
		triedToken = true
		if why := st.canTakeToken(d.Command); why != "" {
			show([]Check{{Name: "Account", Level: style.Bad, Detail: why}})
			return st, true
		}
		_, err := claimLinkToken(ctx, d, st.Cfg, targetServer)
		switch {
		case err == nil:
			st2 := Load(d)
			st2.Skip, st2.Updates, st2.Background = st.Skip, st.Updates, st.Background
			st = st2
			st.Account = CheckAccount(ctx, d, st)
			detail := "linked"
			if st.Account.Linked() {
				detail = st.Account.Me.Text() + " on " + api.Shown(st.Cfg.ServerOrDefault())
			}
			show([]Check{{Name: "Account", Level: style.Good, Detail: detail}})
			return st, true
		case errors.Is(err, errInvalidLinkToken):
			say("  That setup token is not valid. Starting a normal link instead.")
		case errors.Is(err, errExpiredLinkToken):
			say("  That setup token expired or was already used. Starting a normal link instead.")
		default:
			say("  Could not use the setup token (%s). Starting a normal link instead.", reason(err))
		}
		return st, false
	}

	if server != "" && !api.SameServer(server, st.Cfg.ServerOrDefault()) {
		if next, done := claimToken(server); done {
			return next
		}
		if d.LinkServer == nil {
			show([]Check{{Name: "Server", Level: style.Bad, Detail: "cannot change the server here", Fix: "run: " + d.Command("link", "--server", server)}})
			return st
		}
		if err := d.LinkServer(ctx, server); err != nil {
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
		say("  %s Linking it again.", a.Problem())
	}
	if next, done := claimToken(server); done {
		return next
	}
	if why := st.canTakeToken(d.Command); why != "" {
		show([]Check{{Name: "Account", Level: style.Bad, Detail: why}})
		return st
	}
	cfg := st.Cfg
	cfg.PendingLink = nil
	deadline := d.Now().Add(o.LinkWait)
	late := func() bool { return !d.Now().Before(deadline) }
	notInTime := Check{Name: "Account", Level: style.Bad, Detail: "Not approved in time.", Fix: "Approve the code, then run: " + d.Command("init")}
	// lost counts the codes in a row the server forgot before anyone could
	// approve them: a server that answers 404 to every claim ends here.
	lost := 0
	for {
		p, url, err := d.StartLink(ctx, &cfg)
		if err == nil {
			err = shownLink(p, url)
		}
		if err != nil {
			show([]Check{{Name: "Account", Level: style.Bad, Detail: "Could not start a link: " + reason(err) + ".", Fix: "Try again with: " + d.Command("init")}})
			return st
		}
		say("  Approve this computer: open %s where you are signed in to Layerdeck, and check that it shows the code %s.", url, p.Code)
		say("  Waiting up to %s.", o.LinkWait.Round(time.Second))
		pending := false
		for {
			// Wait before each claim, as the screen does: 12 a minute.
			if late() || d.Sleep(ctx, ClaimEvery) != nil {
				show([]Check{notInTime})
				return st
			}
			token, err := d.Claim(ctx, &cfg, p)
			var he *api.HTTPError
			switch {
			case errors.As(err, &he) && (he.Status == 404 || he.Status == 410):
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
			case err == nil:
				pending = true
			}
			if cfg.PendingLink == nil {
				break
			}
		}
		if pending {
			lost = 0
		} else if lost++; lost >= LostCodes {
			show([]Check{lostCodes(d.Command, st.Cfg.ServerOrDefault())})
			return st
		}
		if late() {
			show([]Check{notInTime})
			return st
		}
		say("  The code expired. Here is a new one.")
	}
}

// LostCodes is how many codes in a row the server may forget at their
// first claim before init stops asking for new ones.
const LostCodes = 3

// lostCodes is the check for a server that forgets every code it hands
// out.
func lostCodes(command func(...string) string, server string) Check {
	return Check{Name: "Account", Level: style.Bad,
		Detail: fmt.Sprintf("The server forgot %d link codes in a row: it answered 404 to the first claim of each, so a code cannot be approved there.", LostCodes),
		Fix: "Check that " + api.Shown(server) + " is your Layerdeck server (" + command("link", "--server", "URL") +
			" changes it), or try again later with: " + command("init")}
}

func headlessPrinters(ctx context.Context, d Deps, o Options, st *State, say func(string, ...any), show func([]Check)) {
	ps := &st.Printers
	for _, e := range []string{ps.RemoteErr, ps.FoundErr} {
		if e != "" {
			show([]Check{{Name: "Printers", Level: style.Warn, Detail: e}})
		}
	}
	matched := map[string]bool{}
	for i := range ps.Rows {
		p := &ps.Rows[i]
		key := strings.ToUpper(p.Serial)
		matched[key] = true
		addr, named := o.Printers[key]
		if len(o.Printers) > 0 {
			p.Chosen = named && p.OnAccount && p.Supported
			if named && addr != "" {
				p.Address = addr
			}
		}
		switch {
		case !p.OnAccount && p.Supported:
			text := fmt.Sprintf("%s (%s) is on this network but not on your account. Add it at %s", p.Label(), p.Serial, st.sitePage("/workshop/printers", "Printers"))
			if named {
				show([]Check{{Name: p.Serial, Level: style.Bad, Detail: text + "."}})
				continue
			}
			say("  %s", text)
			continue
		case !p.Supported:
			text := fmt.Sprintf("%s is not followed by this client (%s)", p.Label(), p.Family)
			if named {
				show([]Check{{Name: p.Label(), Level: style.Bad, Detail: text + "."}})
				continue
			}
			say("  %s", text)
			continue
		case p.Chosen && p.Address == "":
			// Nothing to dial: an empty address would reach this computer.
			p.Chosen = false
			show([]Check{{Name: p.Label(), Level: style.Bad,
				Detail: fmt.Sprintf("%s (%s): no address is known: it did not announce itself here, and your account has none for it.", p.Label(), p.Serial),
				Fix:    "Give it (its screen shows it in the network settings): " + d.Command("init", "--non-interactive", "--printer", p.Serial+"=ADDRESS") + ", or run again once it announces itself on this network."}})
			continue
		case !p.Chosen && p.Address == "":
			say("  %s (%s): no address known. Give it with --printer %s=ADDRESS", p.Label(), p.Serial, p.Serial)
			continue
		case !p.Chosen:
			say("  %s (%s): not chosen", p.Label(), p.Serial)
			continue
		}
		say("  %s (%s) at %s", p.Label(), p.Serial, p.Address)
		if f, ok := o.CodeFiles[key]; ok {
			if c := codeFileCheck(f); c.Level == style.Bad {
				show([]Check{c})
				if !p.HasCode() {
					p.Chosen = false // nothing to sign in with: leave its entry as it is
					continue
				}
				say("  kept the access code the config has")
			} else {
				p.CodeFile = f
			}
		}
		in := Inspect(ctx, d, *p)
		p.Inspection = &in
		mqtt, ftps := p.Trusts()
		certs := o.Trust[key]
		trusts := func(t Trust, cert string) bool {
			return (t == TrustNew || (o.Repin && t == TrustChanged)) && slices.Contains(certs, strings.ToLower(cert))
		}
		if trusts(mqtt, in.MQTTCert) {
			p.NewPin = in.MQTTCert
		}
		if trusts(ftps, in.FTPSCert) && !strings.EqualFold(in.FTPSCert, p.Pin()) {
			p.NewFTPSPin = in.FTPSCert
		}
		p.Checks = Verify(ctx, d, *p, d.Command)
		if p.CodeFile != "" && p.entry != nil && p.entry.AccessCode != "" && !accepted(p.Checks) {
			// The file's code is not known to work: the config keeps the
			// access code it has.
			p.CodeFile = ""
			for j, c := range p.Checks {
				if c.Name == "Access code" {
					p.Checks[j].Fix = strings.TrimSpace(c.Fix + " Nothing was replaced: kept the access code the config has.")
				}
			}
		}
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
	for _, serial := range slices.Sorted(maps.Keys(o.Printers)) {
		if !matched[serial] {
			show([]Check{{Name: serial, Level: style.Bad,
				Detail: serial + " is not on your account, and no printer with that serial was heard on this network.",
				Fix:    "Check the serial (the printer's screen shows it), and add the printer at " + st.sitePage("/workshop/printers", "Printers") + ", then run this again."}})
		}
	}
	for _, serial := range slices.Sorted(maps.Keys(o.CodeFiles)) {
		if !matched[serial] {
			say("  --access-code-file %s: no printer with that serial, so nothing was done with it", serial)
		}
	}
	for _, serial := range slices.Sorted(maps.Keys(o.Trust)) {
		if !matched[serial] {
			say("  --trust-cert %s: no printer with that serial, so nothing was trusted", serial)
		}
	}
}

// accepted says whether the printer took the access code.
func accepted(checks []Check) bool {
	for _, c := range checks {
		if c.Name == "Access code" && c.Level == style.Good {
			return true
		}
	}
	return false
}

// codeFileCheck is why an --access-code-file cannot be used: it cannot be
// read, holds no code, or (on Unix) other users can read it. A good file
// is an ok check.
func codeFileCheck(path string) Check {
	const name = "Access code file"
	file := config.SecretPath(path)
	fi, err := os.Stat(file)
	if err == nil && !fi.Mode().IsRegular() {
		err = errors.New("it is not a regular file")
	}
	if err != nil {
		if pe := (*os.PathError)(nil); errors.As(err, &pe) {
			err = pe.Err
		}
		return Check{Name: name, Level: style.Bad, Detail: fmt.Sprintf("cannot read %s: %v.", file, err),
			Fix: "Put the access code (from the printer's screen, its network settings) in that file, readable by you only, then run this again."}
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		return Check{Name: name, Level: style.Bad,
			Detail: fmt.Sprintf("%s holds a secret, but other users can read it (mode %04o), so it was not used.", file, fi.Mode().Perm()),
			Fix:    "chmod 600 " + file + ", then run this again."}
	}
	code, err := (Printer{CodeFile: path}).code()
	switch {
	case err != nil:
		return Check{Name: name, Level: style.Bad, Detail: err.Error() + ".", Fix: "Make the file readable by you, then run this again."}
	case code == "" || strings.ContainsAny(code, " \t") || len(code) > 64:
		return Check{Name: name, Level: style.Bad, Detail: file + " holds no access code on its first line.",
			Fix: "Put the access code from the printer's screen (its network settings) on the file's first line."}
	}
	return Check{Name: name, Level: style.Good, Detail: "read"}
}
