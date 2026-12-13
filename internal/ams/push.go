package ams

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/bambu"
)

// push writes the filament of each spool a person chose to its tray, while
// the printer is idle (Python's Bridge.push). The sync, and a person at
// --ask, may have taken a while: before anything is written the printer's
// state is read again, every report up to a fresh full one, so a print that
// started or an RFID spool that was loaded meanwhile is seen. Each write is
// logged before it is sent.
func (r *runner) push(ctx context.Context, conn *bambu.Conn, p *printer, slots []map[string]any) error {
	if !r.o.push || len(p.state.Pushes(slots, r.o.pushK)) == 0 {
		return nil
	}
	serial := p.entry.Serial
	if err := conn.Refresh(ctx, p.state, func(_ bambu.Message, changed bool) {
		if changed {
			r.noteEmptied(p)
		}
	}); err != nil {
		return fmt.Errorf("no tray was written: the printer's current state could not be read (%w)", err)
	}
	for _, w := range p.state.Pushes(slots, r.o.pushK) {
		what, _ := json.Marshal(w.Command["print"])
		logx.Warnf("%s: setting tray %d: %s", serial, w.Slot+1, what)
		r.say("%s: setting tray %d: %s", serial, w.Slot+1, what)
		if err := conn.Request(ctx, w.Command); err != nil {
			return err
		}
	}
	return nil
}

// drain reads the printer's replies for a moment after a write, so that a
// refusal is said (Python's drain_replies).
func (r *runner) drain(ctx context.Context, conn *bambu.Conn, p *printer) error {
	if !r.o.push {
		return nil
	}
	wait := time.NewTimer(r.env.ReplyWait)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wait.C:
			return nil
		case err := <-conn.Lost():
			return err
		case m := <-conn.Messages():
			if why := bambu.Refusal(m.Msg); why != "" {
				logx.Warnf("%s: %s", p.entry.Serial, why)
				r.say("%s: %s", p.entry.Serial, why)
			}
			r.apply(p, m.Msg)
		}
	}
}
