package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/termsafe"
)

// FetchPrinters reads the account's printers by account.Fetch's rules,
// within api.Timeout. Their text reaches the terminal, so it is made safe
// for it (termsafe.Text), and a local_ip that is not an address is
// dropped: init dials it.
func FetchPrinters(ctx context.Context, c *api.Client, server, token string) ([]Remote, error) {
	ctx, cancel := context.WithTimeout(ctx, api.Timeout)
	defer cancel()
	remote, err := account.Fetch(ctx, c, server, token)
	if err != nil {
		return nil, err
	}
	for i := range remote {
		r := &remote[i]
		r.ID, r.Name, r.Serial, r.Model, r.Family = termsafe.Text(r.ID), termsafe.Text(r.Name), termsafe.Text(r.Serial),
			termsafe.Text(r.Model), termsafe.Text(r.Family)
		if r.LocalIP = strings.TrimSpace(r.LocalIP); r.LocalIP != "" && !validAddress(r.LocalIP) {
			r.LocalIP = ""
		}
	}
	return remote, nil
}

// PrintersState is the printers step: what the account and the network
// said, and a row per printer.
type PrintersState struct {
	Looked    bool
	RemoteErr string
	FoundErr  string
	Rows      []Printer
}

// Printer is one printer of the step: on the account, heard on the
// network, or both.
type Printer struct {
	Serial, Name, PrinterID, Model, Family string
	OnAccount, Heard, Supported            bool
	Announced                              driver.Found
	// Address is where init reaches it: the config's, the announced one,
	// or the account's local_ip.
	Address string
	Chosen  bool
	// Code is an access code typed in, CodeFile a file that holds one
	// (--access-code-file); entry is the config's entry, when there is
	// one.
	Code, CodeFile string
	entry          *config.Printer
	// NewPin and NewFTPSPin are certificates trusted in this run.
	NewPin, NewFTPSPin string
	Inspection         *Inspection
	Checks             []Check
}

// Label is the printer's name, or its serial.
func (p Printer) Label() string {
	if p.Name != "" {
		return p.Name
	}
	return p.Serial
}

// HasCode says whether an access code is known for it.
func (p Printer) HasCode() bool {
	return p.Code != "" || p.CodeFile != "" || (p.entry != nil && (p.entry.AccessCode != "" || p.entry.AccessCodeFile != ""))
}

// code is the access code to try, and why there is none.
func (p Printer) code() (string, error) {
	switch {
	case p.Code != "":
		return p.Code, nil
	case p.CodeFile != "":
		raw, err := os.ReadFile(config.SecretPath(p.CodeFile))
		if err != nil {
			return "", fmt.Errorf("cannot read the access code file %s: %w", config.SecretPath(p.CodeFile), errors.Unwrap(err))
		}
		first, _, _ := strings.Cut(string(raw), "\n")
		return strings.TrimSpace(first), nil
	case p.entry != nil:
		return p.entry.AccessCodeValue()
	}
	return "", nil
}

// Pin is the certificate trusted for MQTT: this run's, else the config's.
func (p Printer) Pin() string {
	if p.NewPin != "" {
		return p.NewPin
	}
	if p.entry != nil {
		return p.entry.CertSHA256
	}
	return ""
}

// FTPSPin is the certificate trusted for FTPS only, when it is not the
// MQTT one.
func (p Printer) FTPSPin() string {
	if p.NewFTPSPin != "" {
		return p.NewFTPSPin
	}
	if p.entry != nil {
		return p.entry.FTPSCertSHA256
	}
	return ""
}

// caFile is the config's CA file, which replaces pinning.
func (p Printer) caFile() string {
	if p.entry != nil {
		return p.entry.CAFile
	}
	return ""
}

// sameSerial says whether a printer heard is the one named: announced
// serials may differ in case.
func sameSerial(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

// entryIndex is the config's entry for serial, matched exactly as
// account.Merge matches it, or -1.
func entryIndex(printers []config.Printer, serial string) int {
	return slices.IndexFunc(printers, func(e config.Printer) bool { return e.Serial == serial })
}

// serialShape is a serial the client follows.
var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// Match joins the account's printers, the printers heard and the config
// by serial: the account's first, in its order, then those heard but not
// on the account. An account printer without a serial takes the serial
// of the last config entry with its printer_id, as account.Merge does. An
// account printer this client can drive is chosen when an address for it
// is known.
func Match(cfg config.Config, remote []Remote, found []driver.Found) []Printer {
	entryOf := func(serial string) *config.Printer {
		if i := entryIndex(cfg.Printers, serial); i >= 0 {
			e := cfg.Printers[i]
			return &e
		}
		return nil
	}
	byID := map[string]string{}
	for _, e := range cfg.Printers {
		if e.PrinterID != "" {
			byID[e.PrinterID] = e.Serial
		}
	}
	heard := func(serial string) (driver.Found, bool) {
		for _, f := range found {
			if sameSerial(f.Serial, serial) {
				return f, true
			}
		}
		return driver.Found{}, false
	}
	var out []Printer
	seen := map[string]bool{}
	for _, r := range remote {
		serial := strings.TrimSpace(r.Serial)
		if serial == "" {
			serial = byID[r.ID]
		}
		p := Printer{Serial: serial, Name: r.Name, PrinterID: r.ID, Model: r.Model, Family: r.Family, OnAccount: true, Supported: r.Bambu()}
		if serial != "" {
			seen[strings.ToUpper(serial)] = true
		}
		if !p.Supported || !serialShape.MatchString(serial) {
			p.Supported = p.Supported && serialShape.MatchString(serial)
			out = append(out, p)
			continue
		}
		p.entry = entryOf(serial)
		p.Announced, p.Heard = heard(serial)
		switch {
		case p.entry != nil && p.entry.IP != "":
			p.Address = p.entry.IP
		case p.Heard:
			p.Address = p.Announced.Address
		default:
			p.Address = r.LocalIP
		}
		if p.Model == "" {
			p.Model = p.Announced.Model
		}
		p.Chosen = p.Address != "" && (p.entry == nil || p.entry.On())
		out = append(out, p)
	}
	for _, f := range found {
		if seen[strings.ToUpper(f.Serial)] {
			continue
		}
		seen[strings.ToUpper(f.Serial)] = true
		out = append(out, Printer{Serial: f.Serial, Name: f.Name, Model: f.Model, Heard: true, Announced: f, Address: f.Address,
			Supported: true, entry: entryOf(f.Serial)})
	}
	return out
}

// Look asks the account and the network for printers, side by side.
func Look(ctx context.Context, d Deps, st State) PrintersState {
	var ps PrintersState
	type remoteAnswer struct {
		remote []Remote
		err    error
	}
	answer := make(chan remoteAnswer, 1)
	go func() {
		r, err := d.Printers(ctx, st.Cfg.ServerOrDefault(), st.token())
		answer <- remoteAnswer{r, err}
	}()
	found, err := d.Discover(ctx, DiscoverFor)
	if err != nil {
		ps.FoundErr = fmt.Sprintf("Printers announcing themselves could not be heard (%v). Type each printer's address instead.", err)
	}
	a := <-answer
	if a.err != nil {
		ps.RemoteErr = "Your account's printers could not be read: " + reason(a.err) + "."
	}
	ps.Rows = Match(st.Cfg, a.remote, found)
	ps.Looked = true
	return ps
}

// Inspection is what the printer's ports answered, before anything secret
// is sent: whether each answers, the certificate each presents, and, with
// a CA file, why a certificate failed the check against it.
type Inspection struct {
	MQTTErr, FTPSErr     string
	MQTTCert, FTPSCert   string
	MQTTCAErr, FTPSCAErr error
	Paused               string
}

// Inspect reaches the printer's two ports and reads their certificates,
// with a running daemon's watcher of it paused meanwhile.
func Inspect(ctx context.Context, d Deps, p Printer) Inspection {
	var in Inspection
	release, err := d.Pause(ctx, p.Serial)
	if err != nil {
		in.Paused = "The running daemon did not step aside from this printer (" + err.Error() + "). If a check fails, try it again in a minute."
	}
	defer release()
	mqtt, ftps := d.Prober.Ports()
	read := func(port string, failed, cert *string, caErr *error) {
		if err := d.Prober.Reach(ctx, p.Address, port); err != nil {
			*failed = err.Error()
			return
		}
		got, err := d.Prober.Presented(ctx, p.Address, p.Serial, port)
		if err != nil {
			*failed = "it answers, but not with TLS (" + err.Error() + ")"
			return
		}
		*cert = got
		if ca := p.caFile(); ca != "" {
			*caErr = d.Prober.VerifyCA(ctx, p.Address, p.Serial, port, ca)
		}
	}
	read(mqtt, &in.MQTTErr, &in.MQTTCert, &in.MQTTCAErr)
	read(ftps, &in.FTPSErr, &in.FTPSCert, &in.FTPSCAErr)
	return in
}

// Trust is how a presented certificate stands.
type Trust int

const (
	// TrustUnknown: the port did not answer with a certificate.
	TrustUnknown Trust = iota
	// Trusted: it is the pinned one (or a CA file decides).
	Trusted
	// TrustNew: nothing is pinned for it yet.
	TrustNew
	// TrustChanged: it is not the pinned one.
	TrustChanged
	// TrustRefused: it failed the check against the CA file.
	TrustRefused
)

// Trusts says how the MQTT and the FTPS certificates stand, as `ams`
// decides: a pinned certificate must match; an FTPS certificate that is
// the MQTT one shares its pin.
func (p Printer) Trusts() (mqtt, ftps Trust) {
	in := p.Inspection
	if in == nil {
		return TrustUnknown, TrustUnknown
	}
	if p.caFile() != "" {
		return checked(in.MQTTCert, in.MQTTCAErr), checked(in.FTPSCert, in.FTPSCAErr)
	}
	pin, fpin := p.Pin(), p.FTPSPin()
	switch {
	case in.MQTTCert == "":
		mqtt = TrustUnknown
	case pin == "":
		mqtt = TrustNew
	case strings.EqualFold(pin, in.MQTTCert):
		mqtt = Trusted
	default:
		mqtt = TrustChanged
	}
	switch {
	case in.FTPSCert == "":
		ftps = TrustUnknown
	case (pin != "" && strings.EqualFold(pin, in.FTPSCert)) || (fpin != "" && strings.EqualFold(fpin, in.FTPSCert)):
		ftps = Trusted
	case fpin != "":
		ftps = TrustChanged
	case strings.EqualFold(in.FTPSCert, in.MQTTCert):
		ftps = mqtt // one certificate, one pin
	default:
		ftps = TrustNew
	}
	return mqtt, ftps
}

// checked is a certificate under a CA file: trusted once the check
// against the CA passed.
func checked(cert string, caErr error) Trust {
	switch {
	case cert == "":
		return TrustUnknown
	case caErr != nil:
		return TrustRefused
	}
	return Trusted
}

// CertAsk is one certificate to ask a person about: the ports it is
// presented on, its fingerprint, and the pin it would replace ("" for a
// first one).
type CertAsk struct {
	MQTT, FTPS bool
	Cert       string
	Pinned     string
}

// Asks are the certificates presented that are new, and, with repin,
// those that changed: one question each, so a yes trusts only the
// fingerprint it showed. A certificate presented on both ports is one
// question.
func (p Printer) Asks(repin bool) []CertAsk {
	in := p.Inspection
	if in == nil {
		return nil
	}
	mqtt, ftps := p.Trusts()
	ok := func(t Trust) bool { return t == TrustNew || (repin && t == TrustChanged) }
	same := in.FTPSCert != "" && strings.EqualFold(in.FTPSCert, in.MQTTCert)
	var out []CertAsk
	shared := same && ok(mqtt) && ok(ftps) // one certificate, one question
	if ok(mqtt) {
		out = append(out, CertAsk{MQTT: true, FTPS: shared, Cert: in.MQTTCert, Pinned: p.Pin()})
	}
	if ok(ftps) && !shared {
		out = append(out, CertAsk{FTPS: true, Cert: in.FTPSCert, Pinned: p.FTPSPin()})
	}
	return out
}

// Trust pins the certificate a person said yes to: as cert_sha256 when it
// is presented on the MQTT port (an FTPS port presenting the same one
// shares that pin), else as ftps_cert_sha256.
func (p *Printer) Trust(a CertAsk) {
	switch {
	case a.MQTT:
		p.NewPin = a.Cert
	case a.FTPS && !strings.EqualFold(a.Cert, p.Pin()):
		p.NewFTPSPin = a.Cert
	}
}

// Short is a fingerprint shortened for a line: its first 16 characters.
func Short(sha string) string {
	if len(sha) <= 16 {
		return sha
	}
	return sha[:16] + "…"
}

// Verify is the printer's checks, from its Inspection and an access code
// tried with the trusted certificate: each says what is blocked and what
// to change on the printer.
func Verify(ctx context.Context, d Deps, p Printer, command func(...string) string) []Check {
	in := p.Inspection
	if in == nil {
		return nil
	}
	mqttPort, ftpsPort := d.Prober.Ports()
	var out []Check
	if in.Paused != "" {
		out = append(out, Check{Name: "Daemon", Level: style.Warn, Detail: in.Paused})
	}
	where := p.Label() + " at " + p.Address
	if in.MQTTErr != "" {
		out = append(out, Check{Name: "Port " + mqttPort, Level: style.Bad,
			Detail: fmt.Sprintf("%s does not answer on port %s (MQTT): %s. Layerdeck cannot follow it.", where, mqttPort, in.MQTTErr),
			Fix:    "Check that the printer is on and on this network, and that " + p.Address + " is its address (its screen shows it in the network settings). A firewall between this computer and the printer must let TCP " + mqttPort + " through."})
	} else {
		out = append(out, Check{Name: "Port " + mqttPort, Level: style.Good, Detail: "answers (MQTT)"})
	}
	if in.FTPSErr != "" {
		out = append(out, Check{Name: "Port " + ftpsPort, Level: style.Warn,
			Detail: fmt.Sprintf("%s does not answer on port %s (FTPS): %s. Plate previews and the grams in the printer's file are not read.", where, ftpsPort, in.FTPSErr),
			Fix:    "A firewall between this computer and the printer must let TCP " + ftpsPort + " through. The rest works without it."})
	} else {
		out = append(out, Check{Name: "Port " + ftpsPort, Level: style.Good, Detail: "answers (FTPS)"})
	}
	mqtt, ftps := p.Trusts()
	out = append(out, certCheck("Certificate", p, mqtt, in.MQTTCert, p.Pin(), in.MQTTCAErr))
	if in.FTPSCert != "" && !strings.EqualFold(in.FTPSCert, in.MQTTCert) {
		out = append(out, certCheck("FTPS cert", p, ftps, in.FTPSCert, p.FTPSPin(), in.FTPSCAErr))
	}
	out = append(out, accessCheck(ctx, d, p, mqtt, command))
	return append(out, modeChecks(p)...)
}

func certCheck(name string, p Printer, t Trust, presented, pin string, caErr error) Check {
	// What waits on this certificate: the access code is sent over MQTT
	// only; an FTPS certificate of its own holds back the plate previews.
	held := "The access code was not sent."
	if name == "FTPS cert" {
		held = "Plate previews are not read from it yet."
	}
	switch t {
	case TrustRefused:
		c := Check{Name: name, Level: style.Bad, Detail: caErr.Error() + ". " + held,
			Fix: "Point ca_file in the config at the CA that signed this printer's certificate (a PEM file), or remove ca_file to pin the certificate instead. Then check again."}
		if errors.Is(caErr, driver.ErrWrongPrinter) {
			c.Fix = "Something else answers at " + p.Address + ", or the serial is not this printer's: check the address on the printer's screen (its network settings)."
		}
		return c
	case Trusted:
		how := "trusted (sha256 " + Short(presented) + ")"
		if p.caFile() != "" {
			how = "checked against the CA file " + p.caFile()
		}
		return Check{Name: name, Level: style.Good, Detail: how}
	case TrustNew:
		return Check{Name: name, Level: style.Warn,
			Detail: "The printer presents a certificate with sha256 " + presented + ". Nothing is pinned for it yet. " + held,
			Fix:    "Trust it if this is your printer, on a network you trust."}
	case TrustChanged:
		return Check{Name: name, Level: style.Bad,
			Detail: "The printer presents a different certificate than the one pinned (pinned " + Short(pin) + ", now " + presented + "). " + held,
			Fix:    "Trust the new one only if you replaced or reset this printer. Otherwise something else answers at " + p.Address + "."}
	}
	return Check{Name: name, Level: style.Info, Detail: "not checked: the port did not answer"}
}

// accessCheck tries the access code with the trusted certificate.
func accessCheck(ctx context.Context, d Deps, p Printer, mqtt Trust, command func(...string) string) Check {
	const name = "Access code"
	code, err := p.code()
	switch {
	case err != nil:
		return Check{Name: name, Level: style.Bad, Detail: err.Error(), Fix: "Make the file readable, or type the code instead."}
	case code == "":
		return Check{Name: name, Level: style.Bad, Detail: "not set, so Layerdeck cannot sign in to the printer.",
			Fix: "Type the access code from the printer's screen (its network settings show it)."}
	case p.Inspection.MQTTErr != "":
		return Check{Name: name, Level: style.Info, Detail: "not checked: port " + firstPort(d) + " does not answer"}
	case mqtt == TrustRefused:
		return Check{Name: name, Level: style.Info, Detail: "not checked: the certificate failed the check against the CA file, so the code was not sent"}
	case mqtt != Trusted:
		return Check{Name: name, Level: style.Info, Detail: "not checked: the certificate is not trusted yet, so the code was not sent"}
	}
	release, perr := d.Pause(ctx, p.Serial)
	defer release()
	_ = perr // said by Inspect already
	checks := d.Prober.Checks(ctx, driver.Printer{Serial: p.Serial, Address: p.Address, AccessCode: code,
		CertSHA256: p.Pin(), FTPSCertSHA256: p.FTPSPin(), CAFile: p.caFile()})
	for _, c := range checks {
		if c.Level == driver.LevelOK && c.ID == "access" {
			return Check{Name: name, Level: style.Good, Detail: "accepted"}
		}
	}
	detail := "refused"
	for _, c := range checks {
		if c.Level != driver.LevelOK {
			detail = c.Detail
		}
	}
	return Check{Name: name, Level: style.Bad, Detail: "The printer did not take the access code: " + detail + ".",
		Fix: "Type the code again exactly as the printer's screen shows it (its network settings). " +
			"Later, " + command("doctor") + " checks the whole setup."}
}

func firstPort(d Deps) string {
	p, _ := d.Prober.Ports()
	return p
}

// modeChecks are LAN-only mode, from the printer's announcement, and
// developer mode, which no firmware reports.
func modeChecks(p Printer) []Check {
	lan := Check{Name: "LAN-only", Level: style.Info}
	switch {
	case !p.Heard:
		lan.Detail = "unknown: the printer did not announce itself to this computer."
	case p.Announced.Connection == "lan":
		lan.Level, lan.Detail = style.Good, "on"
	case p.Announced.Connection == "cloud":
		lan.Detail = "off (cloud mode). Layerdeck follows the printer either way. Sending AMS settings to it may need LAN-only mode with Developer Mode on."
		lan.Fix = "To turn it on: the printer's screen, network settings, LAN Only Mode."
	default:
		lan.Detail = "unknown: the printer's announcement does not say."
	}
	dev := Check{Name: "Dev mode", Level: style.Info,
		Detail: "unknown on this firmware: the printer does not report it.",
		Fix:    "If the printer refuses an AMS change from Layerdeck, turn on Developer Mode under LAN Only Mode on its screen."}
	return []Check{lan, dev}
}
