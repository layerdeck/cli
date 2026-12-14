package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/termsafe"
)

// AccountName is the name of the part that rereads the account's printers.
const AccountName = "account"

// accountWorker reads the account's printers every AccountEvery, writes
// them into the config (account.Merge) and tells the daemon which printers
// to follow. Its fingerprint is the server and the token's mark, so a
// relink starts it again, and it reads at once. It also reads at once when
// the server takes a paused token again (Daemon.accepted).
type accountWorker struct {
	d  *Daemon
	fp string

	// failing is the kind of the last read's failure, "" after one that
	// worked: a warning is logged when it changes, an info line while it
	// stays.
	failing string
	said    string // the read-only lines logged last, so they are said once
	// unwritten is the cause the config last could not be written for,
	// "" after a write that worked, so each cause is warned about once.
	unwritten string
	// update is config.Update; tests swap it.
	update func(change func(c *config.Config) (bool, error)) error
	// skipped are the ids of the account's printers of another family than
	// Bambu said already, so each is said once.
	skipped map[string]bool
}

func (w *accountWorker) Name() string        { return AccountName }
func (w *accountWorker) Fingerprint() string { return w.fp }

func (w *accountWorker) Run(ctx context.Context, report func(state, detail string)) error {
	tick := time.NewTicker(w.d.o.AccountEvery)
	defer tick.Stop()
	for {
		w.read(ctx, report)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-w.d.accountWake:
		}
	}
}

// read is one round: read the list, merge it into the config, and follow
// what it names. A read or a merge that fails keeps the last list.
func (w *accountWorker) read(ctx context.Context, report func(state, detail string)) {
	d := w.d
	server, token, _ := d.settings()
	if token == "" {
		// Not linked, a config that cannot be read, or a token the server
		// refused: nothing to read with until that changes.
		report("idle", "")
		return
	}
	remote, err := d.o.Account(ctx, server, token)
	if err == nil {
		w.sayOthers(remote)
		var serials map[string]bool
		if serials, err = w.merge(remote); err == nil {
			if w.failing != "" {
				logx.Infof("the account's printers can be read again from %s", api.Shown(server))
				w.failing = ""
			}
			d.followAccount(serials)
			report("running", "")
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	keeping := "Following the printers it listed last"
	if !d.accountKnown() {
		keeping = "Following every printer of the config with a printer_id"
	}
	kind, why, fix := "other", fmt.Sprintf("(%v)", err), "If this goes on, check the network and the server address"
	var he *api.HTTPError
	switch {
	case errors.As(err, &he) && he.Status == http.StatusUnauthorized:
		kind, why, fix = "rejected", "("+hint.RejectedToken()+")", ""
	case errors.As(err, &he) && he.Status == http.StatusForbidden:
		kind, why, fix = "forbidden", "(the server does not let this computer's token read them, HTTP 403. Relink with: "+
			hint.Command("link")+")", ""
	}
	msg := fmt.Sprintf("could not read the account's printers from %s %s. %s, and trying again in %s",
		api.Shown(server), why, keeping, d.o.AccountEvery)
	if fix != "" {
		msg += ". " + fix
	}
	if w.failing == kind {
		logx.Infof("%s", msg)
	} else {
		logx.Warnf("%s", msg)
		w.failing = kind
	}
	report("retrying", msg)
}

// sayOthers says once, at info, for each printer of the account that is
// not a Bambu printer, that it is not followed: the server lists every
// printer of the workspace, and this client has a driver for Bambu
// printers only. account.Merge leaves them out.
func (w *accountWorker) sayOthers(remote []account.Remote) {
	for _, r := range remote {
		if r.Bambu() || w.skipped[r.ID] {
			continue
		}
		if w.skipped == nil {
			w.skipped = map[string]bool{}
		}
		w.skipped[r.ID] = true
		logx.Infof("the account's printer %s (%q, family %q) is not a Bambu printer; this client has no driver for it, so it is not followed",
			termsafe.Text(r.ID), r.Name, r.Family)
	}
}

// merge writes remote into the config under its lock and returns the
// account's serials. A config that cannot be written (read-only, or locked
// by another process for too long) is merged in memory only: the account
// still decides which of its printers are followed, and the lines to add by
// hand are logged once.
func (w *accountWorker) merge(remote []account.Remote) (map[string]bool, error) {
	var serials map[string]bool
	var wrote bool
	update := w.update
	if update == nil {
		update = config.Update
	}
	err := update(func(c *config.Config) (bool, error) {
		var changed bool
		serials, changed = account.Merge(c, remote)
		wrote = changed
		return changed, nil
	})
	if err == nil {
		if wrote {
			logx.Infof("wrote the account's printers into the config %s", config.Path())
		}
		w.unwritten = ""
		return serials, nil
	}
	cfg, lerr := config.Load()
	if lerr != nil {
		return nil, lerr
	}
	merged := cfg
	merged.Printers = append([]config.Printer(nil), cfg.Printers...)
	serials, changed := account.Merge(&merged, remote)
	var ro *config.ReadOnlyError
	switch lines := changes(cfg.Printers, merged.Printers); {
	case !errors.As(err, &ro):
		msg := fmt.Sprintf("could not write the account's printers into the config (%v). Following them anyway, and trying again in %s",
			err, w.d.o.AccountEvery)
		if cause := err.Error(); cause != w.unwritten {
			logx.Warnf("%s", msg)
			w.unwritten = cause
		} else {
			logx.Infof("%s", msg)
		}
	case changed && len(lines) > 0:
		msg := fmt.Sprintf("%v. To keep it in line with the account, change it by hand: %s", ro, strings.Join(lines, ", "))
		if msg != w.said {
			logx.Warnf("%s", msg)
			w.said = msg
		}
	}
	return serials, nil
}

// changes says, line by line, what turns before into after: the keys the
// account changed in a printer, and each new printer whole. A new printer
// holds no secret: the account gives none.
func changes(before, after []config.Printer) []string {
	var out []string
	for i, p := range after {
		if i >= len(before) {
			raw, _ := json.Marshal(p)
			out = append(out, fmt.Sprintf(`add to "printers": %s`, raw))
			continue
		}
		b := before[i]
		var lines []string
		if b.PrinterID != p.PrinterID {
			lines = append(lines, config.Line("printer_id", p.PrinterID))
		}
		if b.Name != p.Name {
			lines = append(lines, config.Line("name", p.Name))
		}
		if b.IP != p.IP {
			lines = append(lines, config.Line("ip", p.IP))
		}
		if len(lines) > 0 {
			out = append(out, fmt.Sprintf("in the printer %q set %s", p.Serial, strings.Join(lines, ", ")))
		}
	}
	return out
}
