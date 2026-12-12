package bambu

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// pushall is Python's full-report fixture: an AMS 2 Pro (unit 0), an AMS HT
// (unit 128) and the external spool, with get_version folded in.
func pushall(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../../testdata/bridge/ams2pro_pushall.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// fake is a fake printer with the full report as its pushall answer, and
// the driver and settings that reach it.
func fake(t *testing.T) (*bambutest.Printer, *Driver, driver.Printer) {
	t.Helper()
	p := bambutest.New(t)
	p.SetSnapshot(pushall(t))
	sum := p.CertificateSHA256()
	d := &Driver{MQTTPort: p.MQTTPort, ConnectTimeout: 5 * time.Second, VersionGrace: 50 * time.Millisecond}
	return p, d, driver.Printer{
		Serial: p.Serial, Address: p.Host, AccessCode: p.AccessCode, CertSHA256: hex.EncodeToString(sum[:]),
	}
}

func connect(t *testing.T, d *Driver, p driver.Printer) driver.Session {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := d.Connect(ctx, p)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func next(t *testing.T, s driver.Session) driver.Event {
	t.Helper()
	select {
	case ev, ok := <-s.Events():
		if !ok {
			t.Fatalf("events closed: %v", s.Err())
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5 s")
	}
	return driver.Event{}
}

func TestTheFirstEventIsTheFullReport(t *testing.T) {
	_, d, p := fake(t)
	ev := next(t, connect(t, d, p))
	if !ev.Snapshot || !ev.TraysChanged || !ev.Trays.Complete {
		t.Fatalf("first event = snapshot %v, changed %v, complete %v", ev.Snapshot, ev.TraysChanged, ev.Trays.Complete)
	}
	got := map[int]string{}
	for _, tr := range ev.Trays.Trays {
		got[tr.Slot] = tr.AMSModel + " " + string(tr.State)
	}
	want := map[int]string{
		0: "AMS 2 Pro loaded", 1: "AMS 2 Pro loaded", 2: "AMS 2 Pro empty", 3: "AMS 2 Pro unidentified",
		16: "AMS HT loaded", 254: " loaded",
	}
	if len(got) != len(want) {
		t.Fatalf("slots = %v, want %v", got, want)
	}
	for slot, w := range want {
		if got[slot] != w {
			t.Errorf("slot %d = %q, want %q", slot, got[slot], w)
		}
	}
}

// withoutVersion is the full report without the get_version answer folded
// into it, as a printer that never answers get_version sends it.
func withoutVersion(t *testing.T) []byte {
	t.Helper()
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(pushall(t), &msg); err != nil {
		t.Fatal(err)
	}
	delete(msg, "info")
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// models is each slot's AMS model in an event.
func models(ev driver.Event) map[int]string {
	out := map[int]string{}
	for _, tr := range ev.Trays.Trays {
		out[tr.Slot] = tr.AMSModel
	}
	return out
}

func TestAFullReportWithoutModelsArrivesAfterTheGrace(t *testing.T) {
	printer, d, p := fake(t)
	printer.SetSnapshot(withoutVersion(t))
	d.ConnectTimeout = 0 // the default
	ev := next(t, connect(t, d, p))
	if !ev.Snapshot || !ev.Trays.Complete {
		t.Fatalf("first event = snapshot %v, complete %v", ev.Snapshot, ev.Trays.Complete)
	}
}

// Python's wait_for_snapshot fails only when the state is not complete: a
// full report waiting for get_version outlasts the connect deadline.
func TestAFullReportWaitingForTheModelsOutlastsTheConnectDeadline(t *testing.T) {
	printer, d, p := fake(t)
	printer.SetSnapshot(withoutVersion(t))
	d.ConnectTimeout, d.VersionGrace = 400*time.Millisecond, 1500*time.Millisecond
	ev := next(t, connect(t, d, p))
	if !ev.Snapshot || !ev.Trays.Complete {
		t.Fatalf("first event = snapshot %v, complete %v", ev.Snapshot, ev.Trays.Complete)
	}
	if got := models(ev); got[0] != DefaultAMSModel || got[16] != "AMS HT" {
		t.Fatalf("models = %v, want the defaults", got)
	}
}

func TestAChangeReportBecomesAnEvent(t *testing.T) {
	printer, d, p := fake(t)
	s := connect(t, d, p)
	next(t, s)
	printer.Report([]byte(`{"print":{"command":"push_status","gcode_state":"RUNNING","task_id":"612345678",` +
		`"gcode_start_time":"1764324000","mc_percent":12,"ams":{"tray_now":"1"}}}`))
	ev := next(t, s)
	if ev.Snapshot || ev.Job.Phase != driver.PhaseRunning || ev.Job.Key != "612345678" {
		t.Fatalf("event = %+v", ev)
	}
	if *ev.Job.Percent != 12 || *ev.Job.Tray != 1 || !ev.Job.StartedAt.Equal(time.Unix(1764324000, 0)) {
		t.Fatalf("job = %+v", ev.Job)
	}
}

func TestGetVersionIsAskedAfterTheSubscription(t *testing.T) {
	printer, d, p := fake(t)
	connect(t, d, p)
	var requests []string
	for len(requests) < 2 {
		select {
		case r := <-printer.Requests():
			requests = append(requests, string(r))
		case <-time.After(5 * time.Second):
			t.Fatalf("requests = %q", requests)
		}
	}
	if !strings.Contains(requests[0], "pushall") || !strings.Contains(requests[1], "get_version") {
		t.Fatalf("requests = %q, want pushall then get_version", requests)
	}
}

func TestAnUnpinnedCertificateIsRefusedBeforeTheAccessCode(t *testing.T) {
	printer, d, p := fake(t)
	p.CertSHA256 = ""
	_, err := d.Connect(t.Context(), p)
	var trust *driver.TrustError
	sum := printer.CertificateSHA256()
	if !errors.Is(err, driver.ErrNotTrusted) || !errors.As(err, &trust) || trust.Presented != hex.EncodeToString(sum[:]) {
		t.Fatalf("Connect = %v, want ErrNotTrusted with the fingerprint", err)
	}
	if !driver.NeedsPerson(err) {
		t.Fatal("an untrusted certificate needs a person")
	}
	select {
	case r := <-printer.Requests():
		t.Fatalf("the printer heard %q: the session went past the handshake", r)
	default:
	}
}

func TestAChangedCertificateIsRefused(t *testing.T) {
	_, d, p := fake(t)
	p.CertSHA256 = strings.Repeat("ab", 32)
	if _, err := d.Connect(t.Context(), p); !errors.Is(err, driver.ErrCertificateChanged) {
		t.Fatalf("Connect = %v, want ErrCertificateChanged", err)
	}
}

func TestThePinIsComparedWithoutRegardToCase(t *testing.T) {
	_, d, p := fake(t)
	p.CertSHA256 = strings.ToUpper(p.CertSHA256)
	next(t, connect(t, d, p))
}

func TestACAFileReplacesThePin(t *testing.T) {
	printer, d, p := fake(t)
	ca := filepath.Join(t.TempDir(), "printer.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: printer.Certificate().Raw})
	if err := os.WriteFile(ca, data, 0o600); err != nil {
		t.Fatal(err)
	}
	p.CertSHA256, p.CAFile = "", ca
	next(t, connect(t, d, p))

	p.Serial = "OTHER0000000001"
	if _, err := d.Connect(t.Context(), p); err == nil || !strings.Contains(err.Error(), "not serial OTHER0000000001") {
		t.Fatalf("Connect with another serial = %v", err)
	}
}

func TestAWrongAccessCodeIsRefused(t *testing.T) {
	_, d, p := fake(t)
	p.AccessCode = "00000000"
	if _, err := d.Connect(t.Context(), p); !errors.Is(err, driver.ErrAccessRefused) {
		t.Fatalf("Connect = %v, want ErrAccessRefused", err)
	}
}

func TestMissingSettingsNeedAPerson(t *testing.T) {
	_, d, p := fake(t)
	noAddress, noCode := p, p
	noAddress.Address, noCode.AccessCode = "", ""
	if _, err := d.Connect(t.Context(), noAddress); !errors.Is(err, driver.ErrNoAddress) {
		t.Errorf("no address: %v", err)
	}
	if _, err := d.Connect(t.Context(), noCode); !errors.Is(err, driver.ErrNoAccessCode) {
		t.Errorf("no access code: %v", err)
	}
}

func TestAPrinterWithNoFullReportTimesOut(t *testing.T) {
	printer, d, p := fake(t)
	printer.SetSnapshot([]byte(`{"print":{"command":"push_status","gcode_state":"IDLE"}}`))
	d.ConnectTimeout = 300 * time.Millisecond
	_, err := d.Connect(t.Context(), p)
	if err == nil || !strings.Contains(err.Error(), "no full AMS status") {
		t.Fatalf("Connect = %v", err)
	}
}

func TestASessionEndsForAFreshFullReport(t *testing.T) {
	_, d, p := fake(t)
	d.Resnapshot = 200 * time.Millisecond
	s := connect(t, d, p)
	next(t, s)
	select {
	case _, ok := <-s.Events():
		if ok {
			t.Fatal("an event after the snapshot, with nothing reported")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if !errors.Is(s.Err(), driver.ErrResnapshot) {
		t.Fatalf("Err = %v, want ErrResnapshot", s.Err())
	}
}

// A session that ends itself closes its client: left connected, the client
// would block delivering reports nobody reads.
func TestASessionThatEndsItselfClosesItsClient(t *testing.T) {
	_, d, p := fake(t)
	d.Resnapshot = 200 * time.Millisecond
	s := connect(t, d, p)
	next(t, s)
	select {
	case _, ok := <-s.Events():
		if ok {
			t.Fatal("an event after the snapshot, with nothing reported")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if s.(*session).client.Connected() {
		t.Fatal("the client is still connected after the session ended")
	}
}

func TestALostConnectionEndsTheSession(t *testing.T) {
	printer, d, p := fake(t)
	s := connect(t, d, p)
	next(t, s)
	printer.Close()
	select {
	case _, ok := <-s.Events():
		if ok {
			t.Fatal("an event from a closed printer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the session did not end")
	}
	if s.Err() == nil || driver.NeedsPerson(s.Err()) {
		t.Fatalf("Err = %v, want a lost connection", s.Err())
	}
}

func TestCloseEndsTheSessionQuietly(t *testing.T) {
	_, d, p := fake(t)
	s := connect(t, d, p)
	next(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	if _, ok := <-s.Events(); ok {
		t.Fatal("an event after Close")
	}
}

func TestChecks(t *testing.T) {
	_, d, p := fake(t)
	levels := func(checks []driver.Check) string {
		var out []string
		for _, c := range checks {
			out = append(out, c.ID+"="+string(c.Level))
		}
		return strings.Join(out, " ")
	}
	if got := levels(d.Checks(t.Context(), p)); got != "printer=ok access=ok" {
		t.Errorf("trusted printer: %s", got)
	}
	unpinned := p
	unpinned.CertSHA256 = ""
	if got := levels(d.Checks(t.Context(), unpinned)); got != "printer=ok certificate=warn" {
		t.Errorf("unpinned printer: %s", got)
	}
	wrong := p
	wrong.AccessCode = "00000000"
	if got := levels(d.Checks(t.Context(), wrong)); got != "printer=ok access=fail" {
		t.Errorf("wrong access code: %s", got)
	}
	gone := p
	gone.Address = "127.0.0.2"
	d.MQTTPort = "1"
	if got := levels(d.Checks(t.Context(), gone)); got != "printer=fail" {
		t.Errorf("unreachable printer: %s", got)
	}
}
