// Command bambu-spike checks a real Bambu Lab printer the way the Layerdeck
// driver will talk to it, and writes a redacted report. See README.md.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

type options struct {
	host, serial, codeFile, pin, mqttPort, ftpsPort string
	timeout                                         time.Duration
	legacy, noDiscover                              bool
	discoverSeconds                                 int
}

func addCommon(fs *flag.FlagSet) *options {
	o := &options{}
	fs.StringVar(&o.host, "host", "", "the printer's LAN address (default: found by listening for its announcement)")
	fs.StringVar(&o.serial, "serial", "", "the printer's serial number (required)")
	fs.StringVar(&o.codeFile, "access-code-file", "", "read the LAN access code from this file (default: $LAYERDECK_ACCESS_CODE)")
	fs.StringVar(&o.pin, "pin", "", "require this SHA-256 (hex) for the MQTT certificate (default: report what is presented)")
	fs.StringVar(&o.mqttPort, "mqtt-port", "", "the MQTT port, for a forwarded printer or a test (default 8883)")
	fs.StringVar(&o.ftpsPort, "ftps-port", "", "the FTPS port, for a forwarded printer or a test (default 990)")
	fs.DurationVar(&o.timeout, "timeout", 60*time.Second, "time allowed for each connection, each answer and each whole download")
	fs.BoolVar(&o.legacy, "legacy-ciphers", false, "also offer the TLS cipher suites Go leaves out by default")
	fs.BoolVar(&o.noDiscover, "no-discover", false, "do not listen for printer announcements; --host is then required")
	fs.IntVar(&o.discoverSeconds, "discover-seconds", int(discoveryListen/time.Second), "how long to listen for the printer's announcement, 1 to 60")
	return o
}

// target checks the options before anything connects.
func (o *options) target() (target, error) {
	if o.serial == "" {
		return target{}, errors.New("--serial is required")
	}
	if o.host == "" && o.noDiscover {
		return target{}, errors.New("--host is required with --no-discover")
	}
	if o.discoverSeconds < 1 || o.discoverSeconds > maxListen {
		return target{}, errors.New("--discover-seconds is 1 to 60")
	}
	if o.timeout <= 0 {
		return target{}, errors.New("--timeout must be above zero")
	}
	code := os.Getenv("LAYERDECK_ACCESS_CODE")
	if o.codeFile != "" {
		b, err := os.ReadFile(o.codeFile)
		if err != nil {
			return target{}, fmt.Errorf("reading --access-code-file: %w", err)
		}
		code = string(b)
	}
	if code = strings.TrimSpace(code); code == "" {
		return target{}, errors.New("no access code: run `read -rs LAYERDECK_ACCESS_CODE; export LAYERDECK_ACCESS_CODE` " +
			"(it is not echoed), or pass --access-code-file")
	}
	pin := strings.ToLower(strings.ReplaceAll(o.pin, ":", ""))
	if pin != "" {
		if b, err := hex.DecodeString(pin); err != nil || len(b) != 32 {
			return target{}, errors.New("--pin must be a SHA-256 in hex (64 digits, colons allowed)")
		}
	}
	return target{
		Host: o.host, Serial: o.serial, AccessCode: code, Pin: pin,
		MQTTPort: o.mqttPort, FTPSPort: o.ftpsPort,
		Timeout: o.timeout, LegacyCiphers: o.legacy, Dialer: netDialer{},
	}, nil
}

// interruptContext is cancelled by the first Ctrl-C. It then gives the
// signal back to the system, so a second Ctrl-C ends the process even while
// a check is stuck.
func interruptContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	go stopWhenDone(ctx, stop)
	return ctx, stop
}

func stopWhenDone(ctx context.Context, stop func()) {
	<-ctx.Done()
	stop()
}

// run: 0 the gate passed, 1 it failed, was interrupted, or the report could
// not be written, 2 a usage error, 3 the gate is incomplete.
func run(args []string, stdout, stderr io.Writer) int {
	ctx, stop := interruptContext()
	defer stop()
	return runIn(ctx, args, stdout, stderr)
}

func runIn(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "capture" {
		return runCapture(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "discover" {
		return runDiscover(ctx, args[1:], stdout, stderr)
	}
	fs := flag.NewFlagSet("bambu-spike", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := addCommon(fs)
	file := fs.String("file", "", "a file on the printer to download over FTPS (default: the smallest found)")
	clients := fs.Int("clients", 0, "extra MQTT connections to try while one is open, 0 to 8 (default 0: skip)")
	out := fs.String("out", "", "where to write the redacted report (default bambu-spike-YYYYMMDD-HHMMSS.json here)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "bambu-spike: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if *clients < 0 || *clients > 8 {
		fmt.Fprintln(stderr, "bambu-spike: --clients is 0 to 8")
		return 2
	}
	t, err := o.target()
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike: %v\n", err)
		return 2
	}
	t.File, t.Clients = *file, *clients
	var extra []check
	if c, ok := findPrinter(ctx, o, &t, "bambu-spike", stderr); !ok {
		return 1
	} else if c != nil {
		extra = append(extra, *c)
	}
	path := *out
	if path == "" {
		path = "bambu-spike-" + time.Now().Format("20060102-150405") + ".json"
	}

	rep, err := writeReport(path, spike(ctx, t, extra...), t)
	if err != nil {
		fmt.Fprintf(stderr, "bambu-spike: writing the report: %v\n", err)
		return 1
	}
	interrupted := ctx.Err() != nil
	printSummary(stdout, rep, interrupted)
	fmt.Fprintf(stdout, "\nThe redacted report is in %s.\n", path)
	if interrupted {
		return 1
	}
	return exitCode(rep.Checks)
}
