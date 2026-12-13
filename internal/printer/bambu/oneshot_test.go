package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// The MQTT callback never waits for a reader: reports a person's prompt
// leaves unread pile up, and come out later in order.
func TestTheReportCallbackNeverWaits(t *testing.T) {
	c := newConn("SN1", time.Now, time.Second, time.Second)
	t.Cleanup(c.Close)
	const n = 500
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range n {
			c.report(fmt.Appendf(nil, `{"n":%d}`, i))
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the callback waited for a reader")
	}
	for i := range n {
		m := <-c.Messages()
		if m.Msg["n"] != float64(i) {
			t.Fatalf("report %d is %v", i, m.Msg)
		}
	}
}

// Refresh reads every report up to the full report that answers a new
// pushall, so a change the printer sent meanwhile is in the state.
func TestARefreshSeesWhatChangedSinceTheSnapshot(t *testing.T) {
	fp, d, p := fake(t)
	c := dial(t, d, p)
	st := NewState()
	if err := c.Snapshot(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	fp.Report([]byte(`{"print":{"gcode_state":"RUNNING"}}`))
	if err := c.Refresh(context.Background(), st, nil); err != nil {
		t.Fatal(err)
	}
	if st.Pushes([]map[string]any{{"slot_index": 1.0, "assigned_by": "user", "push": map[string]any{"material": "PLA"}}}, false) != nil {
		t.Error("a push is planned while the printer prints")
	}
}
