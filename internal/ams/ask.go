package ams

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
)

// askForSpools offers the ranked candidates of every slot that needs a
// spool, and assigns each one a person picks (Python's ask_for_spools). It
// says whether anything was assigned.
func (r *runner) askForSpools(ctx context.Context, p *printer, slots []map[string]any) (bool, error) {
	assigned := false
	for _, slot := range slots {
		cands, _ := slot["candidates"].([]any)
		if slot["status"] != "needs_confirmation" || len(cands) == 0 {
			continue
		}
		index, ok := slot["slot_index"].(float64)
		if !ok {
			continue
		}
		out := r.env.Stdout
		fmt.Fprintf(out, "\nSlot %d holds a spool Layerdeck does not know yet. Which is it?\n", int(index)+1)
		for n, c := range cands {
			cand, _ := c.(map[string]any)
			code, _ := cand["short_code"].(string)
			label, _ := cand["label"].(string)
			weight, _ := cand["current_weight_g"].(float64)
			near := ""
			if dist, ok := cand["colour_distance"].(float64); ok {
				near = fmt.Sprintf(", colour distance %.2f", dist)
			}
			fmt.Fprintf(out, "  %d. %s  %s  (%.0f g%s)\n", n+1, clean(code), clean(label), weight, near)
		}
		// As Python's input().strip() and isdigit(): spaces around the
		// number count for nothing, a sign or anything else skips the slot.
		answer := strings.TrimSpace(r.askOn(out, "  number, or Enter to skip: "))
		if answer == "" || strings.Trim(answer, "0123456789") != "" {
			continue
		}
		choice, err := strconv.Atoi(answer)
		if err != nil || choice < 1 || choice > len(cands) {
			continue
		}
		cand, _ := cands[choice-1].(map[string]any)
		spool, _ := cand["spool_id"].(string)
		if spool == "" {
			continue
		}
		if err := r.assign(ctx, p, int(index), spool); err != nil {
			return assigned, err
		}
		assigned = true
	}
	return assigned, nil
}

// assign puts a spool in a slot (PUT /v1/printers/{id}/slots/{slot}).
func (r *runner) assign(ctx context.Context, p *printer, slot int, spool string) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	token, err := cfg.TokenValue()
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New(hint.NotLinked())
	}
	path := "/v1/printers/" + p.entry.PrinterID + "/slots/" + strconv.Itoa(slot)
	if _, _, err := r.env.Client.Do(ctx, http.MethodPut, cfg.ServerOrDefault(), path, map[string]string{"spool_id": spool}, token); err != nil {
		return serverError(p.entry.Serial, err)
	}
	return nil
}
