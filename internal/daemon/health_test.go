package daemon

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/telemetry"
)

const (
	testSerial    = "01P00A123456789"
	testPrinterID = "4b0c5a5e-1f3a-4c2b-9d1e-0a1b2c3d4e5f"
)

func TestHealthNamesAWorkersKindAndItsPrintersIDNeverTheSerial(t *testing.T) {
	failedAt := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	cfg := config.Config{Printers: []config.Printer{{Serial: testSerial, PrinterID: testPrinterID}, {Serial: "OTHER"}}}
	got := healthWorkers([]WorkerHealth{
		{Name: AccountName, State: "running"},
		{Name: HealthName, State: "running"},
		{Name: ListenerName, State: "connected"},
		{Name: OutboxName, State: StateStarting, Restarts: 2, LastFailure: failedAt},
		{Name: "printer/" + testSerial, State: StateFailed, Restarts: 1, LastFailure: failedAt},
		{Name: "printer/OTHER", State: StatePaused},
		{Name: "printer/NEW", State: StateStarting},
		{Name: UpdateName, State: StateStopped},
	}, cfg)
	want := []telemetry.Worker{
		{Name: "account", State: "running"},
		{Name: "listener", State: "running"},
		{Name: "outbox", State: "restarting", Restarts: 2, LastFailureAt: "2026-12-14T10:00:00Z"},
		{Name: "printer", PrinterID: testPrinterID, State: "failed", Restarts: 1, LastFailureAt: "2026-12-14T10:00:00Z"},
		{Name: "printer", State: "stopped"},
		{Name: "printer", State: "running"},
		{Name: "update", State: "stopped"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("workers\n%+v\nwant\n%+v", got, want)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), testSerial) || strings.Contains(string(raw), "OTHER") {
		t.Errorf("a serial was sent: %s", raw)
	}
}

func TestTheStatusOutcomesAreTheTelemetryOnes(t *testing.T) {
	for _, p := range [][2]string{{control.HealthOK, telemetry.Accepted}, {control.HealthTooOld, telemetry.TooOld},
		{control.HealthUnreachable, telemetry.Unreachable}, {control.HealthRefused, telemetry.Refused}, {control.HealthLimited, telemetry.Limited}} {
		if p[0] != p[1] {
			t.Errorf("control %q, telemetry %q", p[0], p[1])
		}
	}
}

// panicky is a printer's worker whose first run panics with an index out
// of range, and later runs work.
type panicky struct{ runs atomic.Int32 }

func (*panicky) Name() string        { return "printer/" + testSerial }
func (*panicky) Fingerprint() string { return "1" }
func (p *panicky) Run(ctx context.Context, report func(string, string)) error {
	if p.runs.Add(1) == 1 {
		indexPastTheEnd(3)
	}
	report("connected", "")
	<-ctx.Done()
	return nil
}

//go:noinline
func indexPastTheEnd(i int) int {
	s := []int{1, 2, 3}
	return s[i]
}

type oneWorker struct{ w Worker }

func (o oneWorker) Workers(config.Config) []Worker { return []Worker{o.w} }

// startReporting runs a daemon on a, with a printer whose worker panics
// once, and health looked at every 20 ms.
func startReporting(t *testing.T, a *fakeAPI, crashes *bool) *running {
	t.Helper()
	ownConfig(t)
	t.Cleanup(telemetry.SetQueuePath(filepath.Join(t.TempDir(), telemetry.QueueName)))
	save(t, config.Config{Server: a.url(), Token: "tok", CrashReports: crashes,
		Printers: []config.Printer{{Serial: testSerial, PrinterID: testPrinterID, IP: "192.168.1.50"}}})
	return start(t, filepath.Join(t.TempDir(), "outbox"), func(o *Options) {
		o.Watchers = oneWorker{&panicky{}}
		o.HealthTick, o.HealthDebounce = 20*time.Millisecond, 50*time.Millisecond
	})
}

func decode(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// printerRestarted is whether a health report gave the printer's worker
// with a restart.
func printerRestarted(t *testing.T, a *fakeAPI) bool {
	for _, raw := range a.posted(telemetry.HealthPath) {
		var h telemetry.Health
		_ = json.Unmarshal(raw, &h)
		for _, w := range h.Workers {
			if w.Name == "printer" && w.Restarts >= 1 && w.State == telemetry.Running {
				return true
			}
		}
	}
	return false
}

// A config without crash_reports has them on: the panic is sent.
func TestAWorkerThatPanicsSendsACrashReportWhenTheyAreOn(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	r := startReporting(t, a, nil)
	eventually(t, "a crash report", func() bool { return len(a.posted(telemetry.CrashesPath)) == 1 })
	raw := a.posted(telemetry.CrashesPath)[0]
	c := decode(t, raw)
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"arch", "client_id", "frames", "kind", "message", "occurred_at", "os", "version", "worker"}; !slices.Equal(keys, want) {
		t.Errorf("keys %v, want %v", keys, want)
	}
	if c["worker"] != "printer" || c["kind"] != "panic" || c["client_id"] != "c1" ||
		!strings.HasPrefix(c["message"].(string), "runtime error: index out of range [3] with length 3") {
		t.Errorf("report %s", raw)
	}
	if _, err := time.Parse(time.RFC3339, c["occurred_at"].(string)); err != nil {
		t.Errorf("occurred_at: %v", err)
	}
	var frames []telemetry.Frame
	b, _ := json.Marshal(c["frames"])
	_ = json.Unmarshal(b, &frames)
	if len(frames) == 0 || frames[0].Func != telemetry.Module+"/internal/daemon.indexPastTheEnd" ||
		frames[0].File != "internal/daemon/health_test.go" || frames[0].Line == 0 {
		t.Fatalf("frames %+v", frames)
	}
	for _, f := range frames {
		if filepath.IsAbs(f.File) || strings.HasPrefix(f.File, "/") || strings.Contains(f.File, `\`) {
			t.Errorf("an absolute path: %+v", f)
		}
	}
	for _, secret := range []string{testSerial, "192.168.1.50", "tok", testenvHome()} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the report holds %q: %s", secret, raw)
		}
	}
	// Health: at the start, then the restart after the debounce; never
	// free text, never the serial or the address.
	eventually(t, "a health report with the restart", func() bool { return printerRestarted(t, a) })
	for _, raw := range a.posted(telemetry.HealthPath) {
		for _, bad := range telemetry.FreeText(raw) {
			t.Errorf("%s in %s", bad, raw)
		}
		if strings.Contains(string(raw), testSerial) || strings.Contains(string(raw), "192.168.1.50") {
			t.Errorf("health holds the printer's serial or address: %s", raw)
		}
	}
	if st := statusOf(t, r); st.Reports.Health != control.HealthOK || !st.Reports.CrashReports {
		t.Errorf("reports %+v", st.Reports)
	}
	if n := len(telemetry.DefaultQueue().Pending()); n != 0 {
		t.Errorf("%d reports still waiting", n)
	}
}

// crash_reports false is a person's choice: nothing is queued or sent.
func TestNoCrashReportIsSentWhenTheyAreOff(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	r := startReporting(t, a, ptr(false))
	eventually(t, "a health report with the restart", func() bool { return printerRestarted(t, a) })
	time.Sleep(100 * time.Millisecond) // a few more rounds of the health part
	if got := a.posted(telemetry.CrashesPath); len(got) != 0 {
		t.Errorf("crash reports sent while off: %q", got)
	}
	if n := len(telemetry.DefaultQueue().Pending()); n != 0 {
		t.Errorf("%d reports queued while off", n)
	}
	if st := statusOf(t, r); st.Reports.CrashReports {
		t.Errorf("reports %+v", st.Reports)
	}
}

// A server without the route (404) is too old: the daemon says so, and
// sends no more health until it starts again.
func TestAServerTooOldGetsOneHealthReportARun(t *testing.T) {
	a := newAPI(t, "tok")
	r := startReporting(t, a, nil)
	eventually(t, "the server too old", func() bool { return statusOf(t, r).Reports.Health == control.HealthTooOld })
	eventually(t, "the restart", func() bool { return statusOf(t, r).Printers[0].State == "connected" })
	time.Sleep(200 * time.Millisecond) // past the debounce of the restart
	if n := len(a.posted(telemetry.HealthPath)); n != 1 {
		t.Errorf("%d health reports to a server too old, want 1", n)
	}
}

func testenvHome() string {
	home, _ := filepath.Abs(filepath.Join(config.Path(), "..", ".."))
	return home
}

func ptr[T any](v T) *T { return &v }
