package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

func dial(t *testing.T, d *Driver, p driver.Printer) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := d.Open(ctx, p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestAOneShotConnectionReadsTheFullReport(t *testing.T) {
	_, d, p := fake(t)
	c := dial(t, d, p)
	st := NewState()
	seen := 0
	if err := c.Snapshot(context.Background(), st, func(Message, bool) { seen++ }); err != nil {
		t.Fatal(err)
	}
	if !st.Complete() || !st.HasModels() || seen == 0 {
		t.Errorf("complete %v, models %v, %d reports", st.Complete(), st.HasModels(), seen)
	}
}

// A command goes to the request topic with the next sequence id in each
// section, as Python's Printer.request numbers them.
func TestACommandIsSentWithASequenceID(t *testing.T) {
	fp, d, p := fake(t)
	c := dial(t, d, p)
	cmd := map[string]any{"print": map[string]any{"command": "ams_filament_setting", "ams_id": 0}}
	if err := c.Request(context.Background(), cmd); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case raw := <-fp.Requests():
			var got map[string]map[string]any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got["print"]["command"] != "ams_filament_setting" {
				continue // pushall and get_version
			}
			if got["print"]["sequence_id"] != "11" {
				t.Errorf("sent %s", raw)
			}
			if _, changed := cmd["print"].(map[string]any)["sequence_id"]; changed {
				t.Error("the caller's command was changed")
			}
			return
		case <-time.After(5 * time.Second):
			t.Fatal("the command did not reach the printer")
		}
	}
}

// A certificate that is not pinned stops the connection before the access
// code is sent, and names the fingerprint presented.
func TestAOneShotConnectionChecksTheCertificateFirst(t *testing.T) {
	fp, d, p := fake(t)
	want := p.CertSHA256
	for _, pin := range []string{"", strings.Repeat("ab", 32)} {
		p.CertSHA256 = pin
		_, err := d.Open(context.Background(), p)
		var trust *driver.TrustError
		if !errors.As(err, &trust) || trust.Presented != want {
			t.Errorf("pin %q: %v", pin, err)
		}
	}
	select {
	case raw := <-fp.Requests():
		t.Errorf("a request reached the printer: %s", raw)
	default:
	}
}

func TestAOneShotConnectionSaysWhenTheCodeIsRefused(t *testing.T) {
	_, d, p := fake(t)
	p.AccessCode = "00000000"
	if _, err := d.Open(context.Background(), p); !errors.Is(err, driver.ErrAccessRefused) {
		t.Errorf("err %v", err)
	}
}

func TestNoFullReportInTimeIsAnError(t *testing.T) {
	fp, d, p := fake(t)
	fp.SetSnapshot([]byte(`{"print":{"gcode_state":"IDLE"}}`))
	d.ConnectTimeout = 300 * time.Millisecond
	c := dial(t, d, p)
	if err := c.Snapshot(context.Background(), NewState(), nil); !errors.Is(err, ErrNoFullReport) {
		t.Errorf("err %v", err)
	}
}
