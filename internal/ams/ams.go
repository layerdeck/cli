// Package ams is `layerdeck ams`: what Python 1.6.13's layerdeck_ams.py did
// by hand, once. It reads a printer's trays and syncs them to the server
// with the body the daemon's watcher sends, and with options trusts a
// certificate, asks for spools, writes a chosen spool's filament to an idle
// tray, records a capture to share, replays a capture or a saved report,
// and tests a plate preview. Following printers all the time is the
// daemon's (`layerdeck run`); while this command talks to a printer, a
// running daemon pauses its watcher of that printer.
package ams

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// Usage is `layerdeck ams --help`.
const Usage = `usage: layerdeck ams [options]

Reads what each AMS tray of a Bambu Lab printer holds, over the local
network, and syncs it to Layerdeck once: for --serial, or for every printer
in the config. The daemon (layerdeck run) does this all the time. While
this command uses a printer, a running daemon steps aside.

    layerdeck ams --serial SN --printer-ip IP --printer-id UUID   # once, saved
    layerdeck ams                      # sync every configured printer once
    layerdeck ams --ask                # ... and pick spools for unknown trays
    layerdeck ams --push               # also set each tray to its spool's filament
    layerdeck ams --dry-run            # print what would be sent, send nothing
    layerdeck ams --from-file r.json --serial SN   # a saved report instead
    layerdeck ams --serial SN --capture r.json     # record a redacted report to share
    layerdeck ams --serial SN --capture r.json --capture-seconds 300   # ... while you load a spool
    layerdeck ams --replay-loads r.json            # the filament loads a capture holds
    layerdeck ams --serial SN --preview-test plate.png   # read the job's plate preview over FTPS

Options:
  --serial SN          the printer's serial. Selects one printer
  --printer-ip IP      the printer's address on your network (saved, with --serial)
  --printer-id UUID    the printer's id on Layerdeck (saved, with --serial)
  --ams-model MODEL    the AMS model when the printer does not say (saved, with --serial)
  --ca-file FILE       Bambu's CA certificate: it, and the serial, decide whether the printer is trusted
  --trust-new-cert SHA256   trust a first-seen certificate with this fingerprint
  --repin              accept a changed printer certificate once
  --ask                pick the spool for trays Layerdeck cannot identify (at a terminal)
  --push               set each idle tray without an RFID tag to the filament of the spool you chose
  --push-k             experimental: also set your tuned pressure advance (implies --push)
  --from-file FILE     read a saved full report or a capture instead of the printer (needs --serial)
  --dry-run            print what would be sent, send nothing
  --capture FILE       record the printer's full report and 60 s of changes to FILE, redacted, to share
  --capture-seconds N  with --capture: record N seconds of changes (up to 1800), e.g. while you load a spool
  --preview-test OUT.png   read the current job's plate preview from the printer over FTPS, save it to OUT.png, send nothing
  --preview-path PATH  with --preview-test: read this 3MF on the printer instead of the job's
  --replay-loads FILE  list the filament loads the daemon would report from a --capture file. Sends nothing
  -v, --verbose        say what the server did with every slot
`

// Python's options that are gone, and what does their work now.
func gone(name string) string {
	switch name {
	case "watch", "all":
		return fmt.Sprintf("--%s is gone: the daemon follows every printer of the account. Run it with %s, "+
			"or install it as a service with %s", name, hint.Command("run"), hint.Command("service", "install"))
	case "server":
		return "--server is gone: linking saves the server. Link with " + hint.Command("link")
	case "no-preview":
		return fmt.Sprintf("--no-preview is gone: put %s in %s", config.Line("ams_preview", false), config.Path())
	}
	return ""
}

// Env is what the command reads and writes besides its arguments. Tests
// point it at fakes.
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	// Terminal is whether Stdin is a person's terminal, for prompts.
	Terminal bool
	Getenv   func(string) string
	Client   *api.Client
	Driver   *bambu.Driver
	// Dial and Socket reach a running daemon.
	Dial   netx.DialFunc
	Socket string
	// Host and Instance go in the tray report's "bridge".
	Host, Instance string
	Now            func() time.Time
	// ReplyWait is how long replies are read after a write: 3 s.
	ReplyWait time.Duration
	// LocalPreview reads a job's preview and grams from the local slicer's
	// temp cache when the printer has no 3MF over FTPS. Nil turns it off.
	LocalPreview func(ctx context.Context, job driver.Job) (driver.Preview, error)
}

// options are the parsed arguments.
type options struct {
	serial, printerIP, printerID, amsModel string
	caFile, trustNewCert                   string
	fromFile, capture, replayLoads         string
	previewTest, previewPath               string
	// captureSeconds is --capture-seconds, -1 when not given.
	captureSeconds                  int
	repin, ask, push, pushK, dryRun bool
	verbose                         bool
}

// usageError is a wrong use of the options: exit 2.
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usagef(format string, args ...any) error { return &usageError{fmt.Sprintf(format, args...)} }

// uuidHex is a printer id once its braces, urn prefix and dashes are gone.
var uuidHex = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)

// normalUUID is Python's str(uuid.UUID(s)): lower case, dashed.
func normalUUID(s string) (string, bool) {
	h := strings.TrimSpace(s)
	h = strings.ReplaceAll(strings.ReplaceAll(h, "urn:", ""), "uuid:", "")
	h = strings.ReplaceAll(strings.Trim(h, "{}"), "-", "")
	if !uuidHex.MatchString(h) {
		return "", false
	}
	h = strings.ToLower(h)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], true
}

func parse(args []string) (options, error) {
	for _, a := range args {
		name := strings.TrimLeft(a, "-")
		name, _, _ = strings.Cut(name, "=")
		if strings.HasPrefix(a, "-") && gone(name) != "" {
			return options{}, &usageError{gone(name)}
		}
	}
	var o options
	fs := flag.NewFlagSet("layerdeck ams", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&o.serial, "serial", "", "")
	fs.StringVar(&o.printerIP, "printer-ip", "", "")
	fs.StringVar(&o.printerID, "printer-id", "", "")
	fs.StringVar(&o.amsModel, "ams-model", "", "")
	fs.StringVar(&o.caFile, "ca-file", "", "")
	fs.StringVar(&o.trustNewCert, "trust-new-cert", "", "")
	fs.BoolVar(&o.repin, "repin", false, "")
	fs.BoolVar(&o.ask, "ask", false, "")
	fs.BoolVar(&o.push, "push", false, "")
	fs.BoolVar(&o.pushK, "push-k", false, "")
	fs.StringVar(&o.fromFile, "from-file", "", "")
	fs.StringVar(&o.capture, "capture", "", "")
	fs.IntVar(&o.captureSeconds, "capture-seconds", -1, "")
	fs.StringVar(&o.replayLoads, "replay-loads", "", "")
	fs.StringVar(&o.previewTest, "preview-test", "", "")
	fs.StringVar(&o.previewPath, "preview-path", "", "")
	fs.BoolVar(&o.dryRun, "dry-run", false, "")
	fs.BoolVar(&o.verbose, "v", false, "")
	fs.BoolVar(&o.verbose, "verbose", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return options{}, err
		}
		return options{}, &usageError{err.Error()}
	}
	if fs.NArg() > 0 {
		return options{}, usagef("unknown argument %q", fs.Arg(0))
	}
	o.push = o.push || o.pushK
	return o, nil
}

// Main runs layerdeck ams with args and returns the exit code: 0, 1 on a
// failure, 2 on a usage error, 130 when ctx ends (Ctrl-C).
func Main(ctx context.Context, args []string, env Env) int {
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.ReplyWait == 0 {
		env.ReplyWait = 3 * time.Second
	}
	if env.Getenv == nil {
		env.Getenv = func(string) string { return "" }
	}
	o, err := parse(args)
	if errors.Is(err, flag.ErrHelp) {
		fmt.Fprint(env.Stdout, Usage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "layerdeck ams: %v\n%s", err, Usage)
		return 2
	}
	r := &runner{o: o, env: env}
	code := r.run(ctx)
	if ctx.Err() != nil {
		return 130
	}
	return code
}

// runner is one run of the command.
type runner struct {
	o   options
	env Env
	in  *bufio.Reader // Stdin, once a prompt has read it
}

func (r *runner) say(format string, args ...any) { fmt.Fprintf(r.env.Stderr, format+"\n", args...) }

func (r *runner) run(ctx context.Context) int {
	o := r.o
	if o.replayLoads != "" {
		return r.replayLoads()
	}
	if o.captureSeconds != -1 && (o.capture == "" || o.captureSeconds < 1 || o.captureSeconds > maxCaptureSeconds) {
		r.say("layerdeck ams: --capture-seconds goes with --capture and is 1 to %d", maxCaptureSeconds)
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		r.say("layerdeck ams: %v. Fix the config, then run: %s", err, hint.Command("ams"))
		return 1
	}
	if o.serial != "" && (o.printerIP != "" || o.printerID != "" || o.amsModel != "") {
		if o.printerID != "" {
			id, ok := normalUUID(o.printerID)
			if !ok {
				r.say("layerdeck ams: --printer-id must be the printer's uuid from Layerdeck")
				return 2
			}
			o.printerID = id
		}
		if err := r.saveEntry(ctx, o); err != nil {
			r.say("layerdeck ams: printer %s: %v", o.serial, err)
			return 1
		}
		if cfg, err = config.Load(); err != nil {
			r.say("layerdeck ams: %v", err)
			return 1
		}
	}
	if o.fromFile != "" && o.serial == "" {
		r.say("layerdeck ams: --from-file needs --serial: a saved report belongs to one printer")
		return 2
	}
	if o.ask && !r.env.Terminal {
		r.say("layerdeck ams: --ask asks at a terminal, and this is not one. Run it in a terminal, or pick the spools on the printer page")
		return 2
	}
	selected, entries := r.selected(cfg)
	if o.capture != "" && (len(selected) != 1 || o.fromFile != "") {
		r.say("layerdeck ams: --capture records one printer: pass --serial, without --from-file")
		return 2
	}
	if o.previewPath != "" && o.previewTest == "" {
		r.say("layerdeck ams: --preview-path goes with --preview-test")
		return 2
	}
	if o.previewTest != "" && (len(selected) != 1 || o.fromFile != "" || o.capture != "") {
		r.say("layerdeck ams: --preview-test reads one printer: pass --serial, without --from-file or --capture")
		return 2
	}
	for _, serial := range selected {
		if why := r.notConfigured(serial, entries[serial]); why != "" {
			r.say("layerdeck ams: %s", why)
			return 2
		}
	}
	if len(selected) == 0 {
		r.say("layerdeck ams: no printer is configured. Add one with: %s",
			hint.Command("ams", "--serial", "SERIAL", "--printer-ip", "IP", "--printer-id", "UUID"))
		return 2
	}
	status := 0
	for _, serial := range selected {
		if err := r.one(ctx, entries[serial]); err != nil {
			if ctx.Err() != nil {
				return 130
			}
			if !errors.Is(err, errFailed) {
				r.say("%s: %v", serial, err)
			}
			status = 1
		}
	}
	return status
}

// selected is the printers to act on: --serial, or every configured one in
// serial order.
func (r *runner) selected(cfg config.Config) ([]string, map[string]config.Printer) {
	entries := map[string]config.Printer{}
	for _, p := range cfg.Printers {
		if _, seen := entries[p.Serial]; !seen {
			entries[p.Serial] = p
		}
	}
	if r.o.serial != "" {
		if _, ok := entries[r.o.serial]; !ok {
			entries[r.o.serial] = config.Printer{Serial: r.o.serial}
		}
		return []string{r.o.serial}, entries
	}
	var out []string
	for serial := range entries {
		out = append(out, serial)
	}
	slices.Sort(out)
	return out, entries
}

// notConfigured says what a printer's entry lacks for this run, and how
// to add it; "" when nothing.
func (r *runner) notConfigured(serial string, p config.Printer) string {
	var missing, words []string
	if p.PrinterID == "" && r.o.capture == "" && r.o.previewTest == "" { // these send nothing to the server
		missing = append(missing, "its id on Layerdeck")
		words = append(words, "--printer-id", "UUID")
	}
	if p.IP == "" && r.o.fromFile == "" {
		missing = append(missing, "its address")
		words = append(words, "--printer-ip", "IP")
	}
	if len(missing) == 0 {
		return ""
	}
	verb := "is"
	if len(missing) > 1 {
		verb = "are"
	}
	return fmt.Sprintf("printer %s is not set up: %s %s missing from %s. Add it with: %s", serial,
		strings.Join(missing, " and "), verb, config.Path(), hint.Command(append([]string{"ams", "--serial", serial}, words...)...))
}

// saveEntry writes --printer-ip, --printer-id and --ams-model into the
// printer's entry (a new one when the config has none), under the config's
// lock, and tells a running daemon. An option not given leaves its value.
func (r *runner) saveEntry(ctx context.Context, o options) error {
	err := config.Update(func(c *config.Config) (bool, error) {
		i := slices.IndexFunc(c.Printers, func(p config.Printer) bool { return p.Serial == o.serial })
		if i < 0 {
			c.Printers = append(c.Printers, config.Printer{Serial: o.serial})
			i = len(c.Printers) - 1
		}
		p := &c.Printers[i]
		before := *p
		if o.printerIP != "" {
			p.IP = o.printerIP
		}
		if o.printerID != "" {
			p.PrinterID = o.printerID
		}
		if o.amsModel != "" {
			p.AMSModel = o.amsModel
		}
		return p.IP != before.IP || p.PrinterID != before.PrinterID || p.AMSModel != before.AMSModel, nil
	})
	if err != nil {
		return err
	}
	r.reloadDaemon(ctx)
	return nil
}

// one runs the command for one printer.
func (r *runner) one(ctx context.Context, p config.Printer) error {
	if r.o.fromFile != "" {
		return r.fromFile(ctx, p)
	}
	if r.o.previewTest != "" {
		release := r.pause(ctx, p.Serial, pauseLease)
		defer release()
		return r.previewTest(ctx, p)
	}
	if r.o.capture != "" {
		seconds := captureSeconds
		if r.o.captureSeconds > 0 {
			seconds = r.o.captureSeconds
		}
		release := r.pause(ctx, p.Serial, time.Duration(seconds+30)*time.Second)
		defer release()
		return r.capture(ctx, p, time.Duration(seconds)*time.Second)
	}
	release := r.pause(ctx, p.Serial, pauseLease)
	defer release()
	return r.once(ctx, p)
}
