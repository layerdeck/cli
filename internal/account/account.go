// Package account reads the account's printers (GET /v1/bridge/printers)
// and brings the config in line with them, as Python's fetch_printers and
// merge_account in layerdeck_ams.py do.
package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
)

// Path is the account's printer list.
const Path = "/v1/bridge/printers"

// ErrNotLinked: there is no token to read the list with.
var ErrNotLinked = errors.New("not linked")

// serialShape is a serial the bridge follows (Python's SERIAL_SHAPE).
var serialShape = regexp.MustCompile(`^[A-Za-z0-9]{1,40}$`)

// BambuFamily is the driver family of a Bambu Lab printer, the only one
// this client has a driver for.
const BambuFamily = "bambu"

// Remote is one printer of GET /v1/bridge/printers. Serial and LocalIP are
// "" when the owner gave none. Family is the printer's driver family
// ("bambu", "prusa", "qidi", ...); a server older than the family lists
// only Bambu printers and gives none.
type Remote struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Serial  string `json:"serial"`
	LocalIP string `json:"local_ip"`
	Model   string `json:"model"`
	Family  string `json:"family"`
}

// Bambu says whether this client's driver follows r: its family is
// BambuFamily, or it has none (an older server).
func (r Remote) Bambu() bool { return r.Family == "" || r.Family == BambuFamily }

// Fetch reads the account's printers with token. An answer that is not a
// list is an error; an item that is not an object, or has no id, is
// skipped; a field of another type than a string reads as not given.
func Fetch(ctx context.Context, c *api.Client, server, token string) ([]Remote, error) {
	if token == "" {
		return nil, fmt.Errorf("%w: %s", ErrNotLinked, hint.NotLinked())
	}
	raw, err := c.GetRaw(ctx, server, Path, token)
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil || items == nil {
		return nil, fmt.Errorf("the server's printer list (%s%s) is not a list", api.Shown(server), Path)
	}
	var out []Remote
	for _, item := range items {
		var fields map[string]any
		if json.Unmarshal(item, &fields) != nil || fields == nil {
			continue
		}
		text := func(key string) string {
			s, _ := fields[key].(string)
			return s
		}
		r := Remote{ID: text("id"), Name: text("name"), Serial: text("serial"), LocalIP: text("local_ip"), Model: text("model"),
			Family: text("family")}
		if r.ID != "" {
			out = append(out, r)
		}
	}
	return out, nil
}

// Merge brings cfg in line with the account (Python's merge_account): each
// Bambu printer (Remote.Bambu; the others are skipped) with a serial of the right shape, the server's (trimmed) or else
// the serial of the last entry whose printer_id is its id, gets its printer_id,
// its name and, when the server has one, its local_ip as ip. A printer not
// in the config gets a new entry; nothing is removed. It returns the
// account's serials, and whether an entry changed or was added (an empty
// list and none are the same).
func Merge(cfg *config.Config, remote []Remote) (serials map[string]bool, changed bool) {
	before := clonePrinters(cfg.Printers)
	byID := map[string]string{}
	for _, p := range cfg.Printers {
		if p.PrinterID != "" {
			byID[p.PrinterID] = p.Serial
		}
	}
	serials = map[string]bool{}
	for _, r := range remote {
		if !r.Bambu() {
			continue
		}
		serial := strings.TrimSpace(r.Serial)
		if serial == "" {
			serial = byID[r.ID]
		}
		if !serialShape.MatchString(serial) {
			continue
		}
		e := entry(cfg, serial)
		e.PrinterID = r.ID
		e.Name = r.Name
		if r.LocalIP != "" {
			e.IP = r.LocalIP
		}
		serials[serial] = true
	}
	return serials, !slices.EqualFunc(before, cfg.Printers, func(a, b config.Printer) bool { return reflect.DeepEqual(a, b) })
}

// entry is the config's entry for serial, appended when there is none.
func entry(cfg *config.Config, serial string) *config.Printer {
	for i := range cfg.Printers {
		if cfg.Printers[i].Serial == serial {
			return &cfg.Printers[i]
		}
	}
	cfg.Printers = append(cfg.Printers, config.Printer{Serial: serial})
	return &cfg.Printers[len(cfg.Printers)-1]
}

// clonePrinters copies the entries, so that a change to one shows.
func clonePrinters(ps []config.Printer) []config.Printer {
	if ps == nil {
		return nil
	}
	return append([]config.Printer(nil), ps...)
}
