package watcher

import (
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// TrayBody is the body of POST /v1/printers/{id}/ams, the watcher's and
// layerdeck ams's alike: every slot, each marked reloaded when it was seen
// empty since the last sync and is not empty now, who sends it (this run's
// instance and this computer), when it was true, and the device facts
// known (none is left out).
func TrayBody(trays driver.TrayReport, emptied map[int]bool, instance, host string, observed time.Time, device map[string]any) map[string]any {
	out := make([]driver.Tray, len(trays.Trays))
	for i, t := range trays.Trays {
		t.Reloaded = emptied[t.Slot] && t.State != driver.TrayEmpty
		out[i] = t
	}
	body := map[string]any{
		"complete":    trays.Complete,
		"trays":       out,
		"bridge":      map[string]string{"instance": instance, "host": host},
		"observed_at": utc(observed),
	}
	if len(device) > 0 {
		body["device"] = device
	}
	return body
}

// FirmwareDevice is the device member for a printer known only by its
// session: its firmware, when it has the server's shape.
func FirmwareDevice(firmware string) map[string]any {
	if !validFirmware(firmware) {
		return nil
	}
	return map[string]any{"firmware": firmware}
}
