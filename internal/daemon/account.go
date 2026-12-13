package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
)

// AccountName is the name of the part that rereads the account's printers.
const AccountName = "account"

// accountWorker reads the account's printers every AccountEvery, writes
// them into the config (account.Merge) and tells the daemon which printers
// to follow. Its fingerprint is the server and the token's mark, so a
// relink starts it again, and it reads at once.
type accountWorker struct {
	d  *Daemon
	fp string

	failing bool   // the last read failed; a warning was logged
	said    string // the read-only lines logged last, so they are said once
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
		var serials map[string]bool
		if serials, err = w.merge(remote); err == nil {
			if w.failing {
				logx.Infof("the account's printers can be read again from %s", api.Shown(server))
				w.failing = false
			}
			d.followAccount(serials)
			report("running", "")
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	keeping := "following the printers it listed last"
	if !d.accountKnown() {
		keeping = "following every printer of the config with a printer_id"
	}
	msg := fmt.Sprintf("could not read the account's printers from %s (%v); %s, and trying again in %s; "+
		"if this goes on, check the network and the server address", api.Shown(server), err, keeping, d.o.AccountEvery)
	if w.failing {
		logx.Infof("%s", msg)
	} else {
		logx.Warnf("%s", msg)
		w.failing = true
	}
	report("retrying", msg)
}

// merge writes remote into the config under its lock and returns the
// account's serials. A config that cannot be written (read-only, or locked
// by another process for too long) is merged in memory only: the account
// still decides which of its printers are followed, and the lines to add by
// hand are logged once.
func (w *accountWorker) merge(remote []account.Remote) (map[string]bool, error) {
	var serials map[string]bool
	var wrote bool
	err := config.Update(func(c *config.Config) (bool, error) {
		var changed bool
		serials, changed = account.Merge(c, remote)
		wrote = changed
		return changed, nil
	})
	if err == nil {
		if wrote {
			logx.Infof("wrote the account's printers into the config %s", config.Path())
		}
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
	switch {
	case !errors.As(err, &ro):
		logx.Warnf("could not write the account's printers into the config (%v); following them anyway, and trying again in %s",
			err, w.d.o.AccountEvery)
	case changed:
		msg := fmt.Sprintf("%v; to keep it in line with the account, change it by hand: %s",
			ro, strings.Join(changes(cfg.Printers, merged.Printers), "; "))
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
