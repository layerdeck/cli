// Package printers is layerdeck printers: the printers in the config and
// the ones announcing themselves on this network, side by side, with the
// network settings each one announces (LAN-only or cloud mode, bound to an
// account or not, firmware). It never prints an access code or a
// certificate fingerprint, only whether one is set.
package printers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/termsafe"
)

const usage = `usage: layerdeck printers [--seconds N] [--json]

Listens for printer announcements for N seconds (default 8, from 1 to 60)
and lists the printers in the config and the ones heard, by serial: name,
model, address, LAN-only or cloud mode, whether the printer is bound to a
Bambu account, firmware, and for a configured printer whether a
certificate is pinned and an access code is set. The code and the
fingerprint are never shown.

    --seconds N   how long to listen
    --json        an array of objects on stdout, nothing else
`

const (
	defaultSeconds = 8
	maxSeconds     = 60
)

// Discover listens for announcements for wait: a driver's Discover.
type Discover func(ctx context.Context, wait time.Duration) ([]driver.Found, error)

// Printer is one row of the listing. The JSON keys are stable.
type Printer struct {
	Serial string `json:"serial"`
	Name   string `json:"name"`
	Model  string `json:"model"`
	// Address is the configured address, else the announced one.
	Address string `json:"address"`
	// AnnouncedAddress is the address the printer announced, "" when not
	// heard.
	AnnouncedAddress string `json:"announced_address"`
	Heard            bool   `json:"heard"`
	InConfig         bool   `json:"in_config"`
	// Connection is "lan", "cloud" or "" (not said, or not heard).
	Connection string `json:"connection"`
	// Bound is "yes", "no" or "" (not said, or not heard).
	Bound    string `json:"bound"`
	Firmware string `json:"firmware"`
	// CertPinned: the config pins a certificate fingerprint.
	CertPinned bool `json:"cert_pinned"`
	// AccessCode is "set" or "not set", never the code.
	AccessCode string `json:"access_code"`

	caFile, codeFile bool
}

type options struct {
	seconds int
	json    bool
}

// parse reads the arguments; help is true for -h or --help.
func parse(args []string) (o options, help bool, err error) {
	o.seconds = defaultSeconds
	for i := 0; i < len(args); i++ {
		name, value, hasValue := strings.Cut(args[i], "=")
		switch name {
		case "-h", "--help":
			return o, true, nil
		case "--json":
			if hasValue {
				return o, false, fmt.Errorf("--json takes no value")
			}
			o.json = true
		case "--seconds":
			if !hasValue {
				if i+1 >= len(args) {
					return o, false, fmt.Errorf("--seconds needs a number")
				}
				i++
				value = args[i]
			}
			n, err := strconv.Atoi(value)
			if err != nil || n < 1 || n > maxSeconds {
				return o, false, fmt.Errorf("--seconds takes a whole number from 1 to %d, not %q", maxSeconds, value)
			}
			o.seconds = n
		default:
			return o, false, fmt.Errorf("unknown argument %q", args[i])
		}
	}
	return o, false, nil
}

// Command is layerdeck printers. It loads the config, listens with
// discover and writes the listing: 0 when it ran, whether or not anything
// was heard; 1 when the config cannot be read or the listener cannot
// start (the configured printers are still listed); 2 for a usage error.
func Command(ctx context.Context, args []string, discover Discover, stdout, stderr io.Writer) int {
	o, help, err := parse(args)
	if help {
		fmt.Fprint(stdout, usage)
		return 0
	}
	if err != nil {
		out.New(stderr, os.Getenv, false).Error("layerdeck printers: ", err.Error(), out.Fix{})
		fmt.Fprint(stderr, usage)
		return 2
	}
	cfg, err := config.Load()
	if err != nil {
		msg := err.Error()
		if path := config.Path(); !strings.Contains(msg, path) {
			msg = fmt.Sprintf("cannot read the config %s: %v", path, err)
		}
		out.New(stderr, os.Getenv, false).Error("layerdeck printers: ", msg, out.Fix{})
		return 1
	}
	return Run(ctx, cfg, time.Duration(o.seconds)*time.Second, o.json, discover, stdout, stderr)
}

// Run listens for wait and writes the configured and heard printers.
func Run(ctx context.Context, cfg config.Config, wait time.Duration, asJSON bool, discover Discover, stdout, stderr io.Writer) int {
	e := out.New(stderr, os.Getenv, false)
	e.Info(fmt.Sprintf("listening for printer announcements for %d s…", int(wait.Seconds())))
	found, listenErr := discover(ctx, wait)
	for _, serial := range Duplicates(cfg.Printers) {
		msg := serial + " is listed twice in the config. Showing the first"
		e.Line(style.Warn, msg, "layerdeck printers: "+msg)
	}
	rows := Merge(cfg.Printers, found)
	if asJSON {
		if err := writeJSON(stdout, rows); err != nil {
			e.Error("layerdeck printers: ", err.Error(), out.Fix{})
			return 1
		}
	} else {
		writeText(out.New(stdout, os.Getenv, false), rows, listenErr == nil)
	}
	switch {
	case listenErr != nil:
		e.Error("layerdeck printers: ", listenErr.Error()+". The printers above are the config's only", out.Fix{})
		return 1
	case len(found) == 0:
		e.Line(style.Warn, strings.TrimSuffix(nothingHeard, "\n"), "")
		if !e.IsStyled() {
			fmt.Fprint(stderr, nothingHeard)
		}
	}
	return 0
}

const nothingHeard = `No printer announced itself. Likely causes:
  - the printer is off, or on another network than this computer.
  - a firewall on this computer drops UDP 2021: allow UDP 2021 from the local network.
The printer's own screen also shows whether it is in LAN-only mode (Settings, Network).
`

// key is a serial as Merge compares it: shown as termsafe.Text shows it,
// without regard to case. "" for no serial.
func key(serial string) string { return strings.ToUpper(termsafe.Text(serial)) }

// Duplicates is each configured serial that an earlier entry already has
// (compared as Merge compares them), as shown.
func Duplicates(configured []config.Printer) []string {
	seen := map[string]bool{}
	var out []string
	for _, c := range configured {
		k := key(c.Serial)
		if k != "" && seen[k] {
			out = append(out, termsafe.Text(c.Serial))
		}
		seen[k] = true
	}
	return out
}

// Merge joins the configured printers and the heard ones by serial,
// compared without regard to case, sorted by serial. A serial listed twice
// in the config is shown once, from its first entry; each configured
// printer without a serial is a row of its own. Text from the config passes
// through termsafe.Text as the announced text does. Address is the
// config's address for a configured printer, even when empty, and the
// announced one only for a printer the config does not have.
func Merge(configured []config.Printer, found []driver.Found) []Printer {
	byKey := map[string]*Printer{}
	var keys []string
	row := func(k, serial string) *Printer {
		if p, ok := byKey[k]; ok {
			return p
		}
		p := &Printer{Serial: serial}
		byKey[k] = p
		keys = append(keys, k)
		return p
	}
	for i, c := range configured {
		k := key(c.Serial)
		if k == "" {
			// Sorted first, in config order; never merged.
			k = fmt.Sprintf("\x00%06d", i)
		}
		p := row(k, termsafe.Text(c.Serial))
		if p.InConfig {
			continue // a serial listed twice: the first entry is the one shown
		}
		p.InConfig = true
		p.Name, p.Address = termsafe.Text(c.Name), termsafe.Text(c.IP)
		p.CertPinned = c.CertSHA256 != ""
		p.caFile = c.CAFile != ""
		p.codeFile = c.AccessCode == "" && c.AccessCodeFile != ""
		p.AccessCode = "not set"
		if c.AccessCode != "" || c.AccessCodeFile != "" {
			p.AccessCode = "set"
		}
	}
	for _, f := range found {
		p := row(key(f.Serial), termsafe.Text(f.Serial))
		p.Heard = true
		p.AnnouncedAddress = termsafe.Text(f.Address)
		if !p.InConfig {
			p.Address = p.AnnouncedAddress
		}
		if p.Name == "" {
			p.Name = f.Name
		}
		p.Model, p.Connection, p.Bound, p.Firmware = f.Model, f.Connection, f.Bound, f.Firmware
	}
	sort.Strings(keys)
	out := make([]Printer, 0, len(keys))
	for _, k := range keys {
		p := *byKey[k]
		if p.AccessCode == "" {
			p.AccessCode = "not set"
		}
		out = append(out, p)
	}
	return out
}

func writeJSON(w io.Writer, rows []Printer) error {
	data, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}

// said is a value the printer announces: "not heard" when it was not
// heard, "not said" when it was heard without it.
func said(p Printer, value string) string {
	switch {
	case !p.Heard:
		return "not heard"
	case value == "":
		return "not said"
	}
	return value
}

// writeText writes one block per printer; listened is false when the
// listener did not start.
func writeText(o *out.Out, rows []Printer, listened bool) {
	w := o.Writer()
	switch {
	case len(rows) == 0 && listened:
		o.Info("No printers: none in the config, none heard.")
		return
	case len(rows) == 0:
		o.Warn("No printers in the config, and none could be heard: the listener did not start.")
		return
	}
	for i, p := range rows {
		if i > 0 {
			fmt.Fprintln(w)
		}
		serial := p.Serial
		if serial == "" {
			serial = "(no serial)"
		}
		where, level := "in the config, heard", style.Good
		switch {
		case !p.Heard:
			where, level = "in the config, NOT HEARD", style.Warn
		case !p.InConfig:
			where, level = "heard, NOT IN THE CONFIG", style.Warn
		}
		if o.IsStyled() {
			st := o.Style()
			fmt.Fprintf(w, "%s %s %s\n", st.Check(level), st.Bold(serial), st.Dim("("+where+")"))
		} else {
			fmt.Fprintf(w, "%s (%s)\n", serial, where)
		}
		line := func(label, value string) { fmt.Fprintf(w, "  %-15s %s\n", label+":", value) }
		name := p.Name
		if name == "" {
			name = "none"
		}
		line("name", name)
		line("model", said(p, p.Model))
		line("address", address(p))
		line("mode", said(p, map[string]string{"lan": "LAN only", "cloud": "cloud"}[p.Connection]))
		line("Bambu account", said(p, map[string]string{"yes": "bound", "no": "not bound"}[p.Bound]))
		line("firmware", said(p, p.Firmware))
		if p.InConfig {
			cert := "not pinned"
			switch {
			case p.CertPinned:
				cert = "pinned"
			case p.caFile:
				cert = "not pinned (a CA file checks it)"
			}
			line("certificate", cert)
			code := p.AccessCode
			if p.codeFile {
				code = "set (in a file, not checked)"
			}
			line("access code", code)
		}
	}
}

// address is the configured address, and the announced one when it
// differs.
func address(p Printer) string {
	switch {
	case !p.InConfig:
		return p.AnnouncedAddress + " (announced)"
	case p.Address == "" && p.AnnouncedAddress != "":
		return p.AnnouncedAddress + " (announced, none in the config)"
	case p.Address == "":
		return "none in the config"
	case p.AnnouncedAddress != "" && p.AnnouncedAddress != p.Address:
		return p.Address + " in the config, but the printer announces " + p.AnnouncedAddress
	}
	return p.Address
}
