package ams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/watcher"
)

// printer is one printer as the run reads it: its entry, the trays merged
// so far, and the slots seen empty since the last sync.
type printer struct {
	entry   config.Printer
	state   *bambu.State
	emptied map[int]bool
}

func newPrinter(entry config.Printer) *printer {
	return &printer{entry: entry, state: bambu.NewState(), emptied: map[int]bool{}}
}

// apply merges one report and notes the slots it left empty.
func (r *runner) apply(p *printer, msg map[string]any) {
	if p.state.Apply(msg) {
		r.noteEmptied(p)
	}
}

func (r *runner) noteEmptied(p *printer) {
	for _, t := range p.state.Report(r.model(p.entry)).Trays {
		if t.State == driver.TrayEmpty {
			p.emptied[t.Slot] = true
		}
	}
}

// model names an AMS unit the printer does not: --ams-model, the entry's,
// or the default.
func (r *runner) model(entry config.Printer) string {
	switch {
	case r.o.amsModel != "":
		return r.o.amsModel
	case entry.AMSModel != "":
		return entry.AMSModel
	}
	return bambu.DefaultAMSModel
}

// once is Python's Bridge.once for a printer on the network: connect,
// wait for the full report, and sync.
func (r *runner) once(ctx context.Context, entry config.Printer) error {
	conn, err := r.connect(ctx, entry)
	if err != nil {
		return err
	}
	defer conn.Close()
	p := newPrinter(entry)
	if err := conn.Snapshot(ctx, p.state, func(_ bambu.Message, changed bool) {
		if changed {
			r.noteEmptied(p)
		}
	}); err != nil {
		return err
	}
	_, err = r.sync(ctx, p, r.env.Now())
	return err
}

// fromFile syncs a saved full report, or a capture, as if the printer had
// sent it when the file was last written.
func (r *runner) fromFile(ctx context.Context, entry config.Printer) error {
	path := r.o.fromFile
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("%s is not JSON (%w)", path, err)
	}
	p := newPrinter(entry)
	msg, _ := doc.(map[string]any)
	if bambu.IsCapture(msg) {
		for _, m := range bambu.CaptureMessages(msg) {
			r.apply(p, m.Msg)
		}
	} else if msg != nil {
		r.apply(p, msg)
	}
	if !p.state.Complete() {
		return fmt.Errorf("%s is not a full pushall report", path)
	}
	_, err = r.sync(ctx, p, info.ModTime())
	return err
}

// connect opens the one-shot connection to the entry's printer.
func (r *runner) connect(ctx context.Context, entry config.Printer) (*bambu.Conn, error) {
	dp, err := r.driverPrinter(entry)
	if err != nil {
		return nil, err
	}
	conn, err := r.env.Driver.Open(ctx, dp)
	if err != nil {
		return nil, r.connectError(entry, err)
	}
	return conn, nil
}

// connectError says what failed, and what fixes it.
func (r *runner) connectError(entry config.Printer, err error) error {
	serial := entry.Serial
	var trust *driver.TrustError
	switch {
	case errors.As(err, &trust) && errors.Is(err, driver.ErrNotTrusted):
		return fmt.Errorf("the certificate of printer %s is not trusted yet (sha256 %s); trust it with: %s",
			serial, trust.Presented, hint.Command("ams", "--serial", serial, "--trust-new-cert", trust.Presented))
	case errors.As(err, &trust):
		return fmt.Errorf("printer %s at %s presented a different TLS certificate than before (sha256 %s); "+
			"not sending the access code. If you replaced or reset the printer, run: %s",
			serial, entry.IP, trust.Presented, hint.Command("ams", "--serial", serial, "--repin"))
	case errors.Is(err, driver.ErrAccessRefused):
		return fmt.Errorf("printer %s refused the LAN access code; check the code on the printer's screen and %s",
			serial, codeFix(entry))
	}
	return err
}

// codeFix is where a person puts the access code of a printer.
func codeFix(entry config.Printer) string {
	if entry.AccessCodeFile != "" {
		return "write it to " + config.SecretPath(entry.AccessCodeFile)
	}
	return fmt.Sprintf("put %s in the entry of printer %s in %s", config.Line("access_code_file", "FILE"), entry.Serial, config.Path())
}

// accessCode is the printer's LAN access code: $LAYERDECK_ACCESS_CODE with
// --serial (one variable cannot be every printer's), else the entry's.
func (r *runner) accessCode(entry config.Printer) (string, error) {
	if r.o.serial != "" {
		if code := strings.TrimSpace(r.env.Getenv("LAYERDECK_ACCESS_CODE")); code != "" {
			return code, nil
		}
	}
	code, err := entry.AccessCodeValue()
	if err != nil {
		return "", fmt.Errorf("no LAN access code for printer %s (%w); %s", entry.Serial, err, codeFix(entry))
	}
	if code == "" {
		return "", fmt.Errorf("no LAN access code for printer %s; %s (the code is on the printer's screen), "+
			"or set LAYERDECK_ACCESS_CODE and pass --serial %s", entry.Serial, codeFix(entry), entry.Serial)
	}
	return code, nil
}

func (r *runner) driverPrinter(entry config.Printer) (driver.Printer, error) {
	code, err := r.accessCode(entry)
	if err != nil {
		return driver.Printer{}, err
	}
	return driver.Printer{
		Serial: entry.Serial, Address: entry.IP, AccessCode: code,
		CertSHA256: entry.CertSHA256, FTPSCertSHA256: entry.FTPSCertSHA256,
		CAFile: entry.CAFile, AMSModel: r.model(entry),
	}, nil
}

// sync sends what every slot holds (POST /v1/printers/{id}/ams) with the
// body the watcher sends, and returns the server's slots. With --dry-run
// it prints the body and sends nothing.
func (r *runner) sync(ctx context.Context, p *printer, observed time.Time) ([]map[string]any, error) {
	body := watcher.TrayBody(p.state.Report(r.model(p.entry)), p.emptied, r.env.Instance, r.env.Host, observed,
		watcher.FirmwareDevice(p.state.Firmware()))
	if r.o.dryRun {
		var out bytes.Buffer
		enc := json.NewEncoder(&out)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(body); err != nil {
			return nil, err
		}
		_, err := r.env.Stdout.Write(out.Bytes())
		return nil, err
	}
	cfg, err := config.Load() // afresh: a relink may have changed the token
	if err != nil {
		return nil, err
	}
	token, err := cfg.TokenValue()
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New(hint.NotLinked())
	}
	serial := p.entry.Serial
	_, answer, err := r.env.Client.Do(ctx, http.MethodPost, cfg.ServerOrDefault(), "/v1/printers/"+p.entry.PrinterID+"/ams", body, token)
	if err != nil {
		return nil, serverError(serial, err)
	}
	clear(p.emptied)
	var slots []map[string]any
	list, _ := answer["slots"].([]any)
	for _, s := range list {
		slot, ok := s.(map[string]any)
		if !ok {
			continue
		}
		slots = append(slots, slot)
		index, _ := slot["slot_index"].(float64)
		status, _ := slot["status"].(string)
		logx.Infof("%s: slot %d: %s", serial, int(index), status)
		if r.o.verbose {
			r.say("slot %d: %s", int(index), clean(status))
		}
		switch status {
		case "auto_assigned":
			r.say("slot %d: matched automatically; undo on the printer page if it is wrong", int(index)+1)
		case "needs_confirmation":
			r.say("slot %d: pick its spool on the printer page or run %s", int(index)+1,
				hint.Command("ams", "--serial", serial, "--ask"))
		}
	}
	return slots, nil
}

// serverError is a refused request in a person's words.
func serverError(serial string, err error) error {
	var he *api.HTTPError
	if !errors.As(err, &he) {
		return err
	}
	switch he.Status {
	case http.StatusUnauthorized:
		return errors.New(hint.RejectedToken())
	case http.StatusGone:
		return fmt.Errorf("printer %s was archived on the website; restore it there to sync it again", serial)
	case http.StatusTooManyRequests:
		wait := "a minute"
		if s := he.Header.Get("Retry-After"); s != "" {
			wait = clean(s) + " s"
		}
		return fmt.Errorf("the server asked to wait %s; try again then", wait)
	}
	if msg := serverMessage(he.Body); msg != "" {
		return fmt.Errorf("the server answered %d: %s", he.Status, msg)
	}
	return fmt.Errorf("the server answered %d", he.Status)
}

// serverMessage is the sentence the server answered an error with.
func serverMessage(body map[string]any) string {
	if msg, ok := body["message"].(string); ok {
		return clean(msg)
	}
	if e, ok := body["error"].(map[string]any); ok {
		if msg, ok := e["message"].(string); ok {
			return clean(msg)
		}
	}
	return ""
}

// clean is text from outside, safe for a terminal: no control or format
// characters, at most 300 runes.
func clean(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 300 {
		s = string(r[:300])
	}
	return s
}
