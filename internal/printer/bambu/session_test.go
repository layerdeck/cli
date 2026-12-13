package bambu

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	if ev.Job.Percent == nil || ev.Job.Tray == nil {
		t.Fatalf("job = %+v, want a percent and a tray", ev.Job)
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
	heardNothing(t, printer)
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

	// Signed by the CA, but another printer's: the address or the serial is
	// wrong, not the CA file.
	p.Serial = "OTHER0000000001"
	_, err := d.Connect(t.Context(), p)
	if !errors.Is(err, driver.ErrWrongPrinter) || !errors.Is(err, driver.ErrCAFile) || !driver.NeedsPerson(err) ||
		!strings.Contains(err.Error(), "not serial OTHER0000000001") {
		t.Fatalf("Connect with another serial = %v, want ErrWrongPrinter", err)
	}
	if strings.Contains(err.Error(), p.AccessCode) {
		t.Fatalf("the error shows the access code: %v", err)
	}
}

// heardNothing fails when the printer got a request: the session went past
// the handshake.
func heardNothing(t *testing.T, printer *bambutest.Printer) {
	t.Helper()
	select {
	case r := <-printer.Requests():
		t.Fatalf("the printer heard %q: the session went past the handshake", r)
	default:
	}
}

// writePEM writes a certificate as a PEM file and returns its path.
func writePEM(t *testing.T, der []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A missing CA file is named once, and is still a missing file.
func TestAMissingCAFileIsNamedOnce(t *testing.T) {
	_, d, p := fake(t)
	p.CertSHA256, p.CAFile = "", filepath.Join(t.TempDir(), "none.pem")
	_, err := d.Connect(t.Context(), p)
	if !errors.Is(err, driver.ErrCAFile) || !errors.Is(err, fs.ErrNotExist) || strings.Count(err.Error(), p.CAFile) != 1 {
		t.Fatalf("Connect = %v, want the file named once", err)
	}
}

// ca_file may start with "~/", as access_code_file may.
func TestACAFileInTheHomeFolder(t *testing.T) {
	printer, d, p := fake(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	ca := writePEM(t, printer.Certificate().Raw)
	if err := os.Rename(ca, filepath.Join(home, "printer-ca.pem")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(filepath.Join(home, "printer-ca.pem")) })
	p.CertSHA256, p.CAFile = "", "~/printer-ca.pem"
	next(t, connect(t, d, p))
}

// A CA file that cannot be used needs a person, as a pin does: retrying
// cannot fix it.
func TestABadCAFileNeedsAPerson(t *testing.T) {
	printer, d, p := fake(t)
	notPEM := filepath.Join(t.TempDir(), "ca.txt")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := bambutest.New(t) // a printer whose certificate did not sign this one's
	for _, c := range []struct{ name, file, want string }{
		{"missing", filepath.Join(t.TempDir(), "none.pem"), "cannot read"},
		{"not PEM", notPEM, "holds no PEM certificate"},
		{"another CA", writePEM(t, other.Certificate().Raw), "is not signed by"},
	} {
		t.Run(c.name, func(t *testing.T) {
			q := p
			q.CertSHA256, q.CAFile = "", c.file
			_, err := d.Connect(t.Context(), q)
			if !errors.Is(err, driver.ErrCAFile) || errors.Is(err, driver.ErrWrongPrinter) || !driver.NeedsPerson(err) {
				t.Fatalf("Connect = %v, want ErrCAFile, not ErrWrongPrinter", err)
			}
			if !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "printer "+p.Serial) ||
				strings.Contains(err.Error(), p.AccessCode) {
				t.Fatalf("Connect = %v, want %q and the printer, never the access code", err, c.want)
			}
			heardNothing(t, printer)
			checks := d.Checks(t.Context(), q)
			last := checks[len(checks)-1]
			if last.ID != CheckCertificate || last.Level != driver.LevelFail || !strings.Contains(last.Detail, c.want) {
				t.Fatalf("Checks = %+v, want a failed %s check", checks, CheckCertificate)
			}
		})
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
	if err := s.Err(); err != nil {
		t.Fatalf("Err = %v after Close, want nil", err)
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
	missingCA := unpinned
	missingCA.CAFile = filepath.Join(t.TempDir(), "none.pem")
	if got := levels(d.Checks(t.Context(), missingCA)); got != "certificate=fail" {
		t.Errorf("missing CA file: %s", got)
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

// ended waits for the session's events to close and returns its error.
func ended(t *testing.T, s driver.Session) error {
	t.Helper()
	for {
		select {
		case _, ok := <-s.Events():
			if !ok {
				return s.Err()
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the session did not end")
		}
	}
}

// panicsAfter is a clock that panics from its n+1st reading on, with a
// value that must not reach the error.
func panicsAfter(n int32) func() time.Time {
	var calls atomic.Int32
	return func() time.Time {
		if calls.Add(1) > n {
			panic("code-SECRET")
		}
		return time.Now()
	}
}

// A panic in the session's goroutine fails Connect, or ends a session
// under way, with an error that names it: the watcher's Run returns it and
// the daemon starts the watcher again. Left alone, it would end the daemon.
func TestAPanicInTheSessionEndsIt(t *testing.T) {
	want := "the session of printer " + bambutest.DefaultSerial + " panicked (string)"
	t.Run("before the first event", func(t *testing.T) {
		_, d, p := fake(t)
		d.Now = panicsAfter(0)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s, err := d.Connect(ctx, p)
		if s != nil || err == nil || err.Error() != want {
			t.Fatalf("Connect = %v, %v; want %q", s, err, want)
		}
	})
	t.Run("under way", func(t *testing.T) {
		printer, d, p := fake(t)
		d.Now = panicsAfter(1) // the first event reads the clock once
		s := connect(t, d, p)
		next(t, s)
		printer.Report([]byte(`{"print":{"command":"push_status","mc_percent":12}}`))
		if err := ended(t, s); err == nil || err.Error() != want {
			t.Fatalf("Err = %v, want %q", err, want)
		}
	})
}

// A panic in a callback of the MQTT client, which runs on the client's
// goroutine, ends the session in the same way, and run closes the client.
func TestAPanicInACallbackEndsTheSession(t *testing.T) {
	_, d, p := fake(t)
	s := connect(t, d, p)
	next(t, s)
	func() {
		defer s.(*session).guard("the report callback")
		panic("code-SECRET")
	}()
	want := "the report callback of printer " + bambutest.DefaultSerial + " panicked (string)"
	if err := ended(t, s); err == nil || err.Error() != want {
		t.Fatalf("Err = %v, want %q", err, want)
	}
	select {
	case <-s.(*session).done:
	case <-time.After(5 * time.Second):
		t.Fatal("run did not return")
	}
}

func TestAnEventCarriesTheFirmware(t *testing.T) {
	_, d, p := fake(t)
	if ev := next(t, connect(t, d, p)); ev.Firmware != "01.01.00.00" {
		t.Fatalf("firmware = %q", ev.Firmware)
	}
}

// A load from the printer's screen reaches the watcher on the event of the
// report that finished it, never twice; a new session starts with a
// baseline.
func TestALoadFinishedOnThePrinterArrivesOnAnEvent(t *testing.T) {
	printer, d, p := fake(t)
	full, err := json.Marshal(idleFull(t, 255))
	if err != nil {
		t.Fatal(err)
	}
	printer.SetSnapshot(full)
	s := connect(t, d, p)
	if ev := next(t, s); len(ev.Loads.Finished) != 0 || ev.Loads.InJob {
		t.Fatalf("snapshot loads = %+v", ev.Loads)
	}
	var finished []driver.Load
	for _, msg := range loadFromScreen(1, 255) {
		data, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		printer.Report(data)
		finished = append(finished, next(t, s).Loads.Finished...)
	}
	if len(finished) != 1 || finished[0].Slot != 1 || finished[0].Filament.Material != "PETG" {
		t.Fatalf("loads = %+v", finished)
	}
	_ = s.Close()

	// The printer now feeds tray 1: a new session takes it as its baseline.
	loaded, err := json.Marshal(idleFull(t, 1))
	if err != nil {
		t.Fatal(err)
	}
	printer.SetSnapshot(loaded)
	if ev := next(t, connect(t, d, p)); len(ev.Loads.Finished) != 0 {
		t.Fatalf("a new session reported the loaded tray: %+v", ev.Loads)
	}
}
