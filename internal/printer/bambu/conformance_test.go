package bambu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/printer/driver/drivertest"
)

type harness struct {
	printer  *bambutest.Printer
	driver   *Driver
	settings driver.Printer
}

func (h *harness) Driver() driver.Driver   { return h.driver }
func (h *harness) Printer() driver.Printer { return h.settings }

func (h *harness) Distrust(p driver.Printer) driver.Printer {
	p.CertSHA256 = strings.Repeat("0", 64)
	return p
}

// Report sends what a Bambu printer sends at each step of a job.
func (h *harness) Report(t *testing.T, key string, step drivertest.Step) {
	t.Helper()
	state := map[drivertest.Step]string{
		drivertest.StepPrepare: "PREPARE", drivertest.StepRun: "RUNNING",
		drivertest.StepFinish: "FINISH", drivertest.StepFail: "FAILED",
	}[step]
	msg, err := json.Marshal(map[string]any{"print": map[string]any{
		"command": "push_status", "gcode_state": state, "task_id": key, "mc_percent": 10,
	}})
	if err != nil {
		t.Fatal(err)
	}
	h.printer.Report(msg)
}

func TestConformance(t *testing.T) {
	p, d, settings := fake(t)
	// Port 0: Discover binds a port of its own, so the suite never takes
	// UDP 2021 from Bambu Studio on the machine running the tests.
	d.DiscoveryPort = "0"
	drivertest.Run(t, &harness{printer: p, driver: d, settings: settings})
}
