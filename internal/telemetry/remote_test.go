package telemetry

import (
	"encoding/json"
	"testing"
	"time"
)

const requestID = "7f1c2f0e-3b7a-4f7e-9a51-0d1d2c3b4a59"

// A report with the settings and an update is the contract's shape, and
// the guard finds nothing in it.
func TestAReportWithSettingsAndAnUpdateHasTheContractsShape(t *testing.T) {
	h := Clean(Health{ClientID: "c1", Version: "2.0.0-alpha.5", Problems: []string{}, Workers: []Worker{},
		Settings: &Settings{AutoUpdate: true, UpdateChannel: "pre-release", CrashReports: true, RemoteUpdate: true,
			Service: ServiceSystemdUser, ServiceManaged: ManagedByLayerdeck, PrintersFollowed: 1},
		Update: &UpdateReport{RequestID: requestID, State: "checking", From: "2.0.0-alpha.4", To: "2.0.0-alpha.5",
			At: "2026-12-14T16:00:00Z"},
		SentAt: "2026-12-14T16:00:01Z"})
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"client_id":"c1","version":"2.0.0-alpha.5","problems":[],"workers":[],` +
		`"settings":{"auto_update":true,"update_channel":"pre-release","crash_reports":true,"remote_update":true,` +
		`"service":"systemd-user","service_managed":"layerdeck","printers_followed":1},` +
		`"update":{"request_id":"` + requestID + `","state":"checking","from":"2.0.0-alpha.4","to":"2.0.0-alpha.5","at":"2026-12-14T16:00:00Z"},` +
		`"sent_at":"2026-12-14T16:00:01Z"}`
	if string(raw) != want {
		t.Errorf("got\n%s\nwant\n%s", raw, want)
	}
	if bad := FreeText(raw); len(bad) > 0 {
		t.Errorf("free text: %v", bad)
	}
	// An automatic update has an empty request id, and a failure a code.
	h.Update = &UpdateReport{State: "failed", From: "2.0.0-alpha.4", Reason: "signature_mismatch", At: "2026-12-14T16:00:00Z"}
	raw, _ = json.Marshal(Clean(h))
	if bad := FreeText(raw); len(bad) > 0 {
		t.Errorf("free text: %v in %s", bad, raw)
	}
}

// The guard covers the new keys: a value outside the allow-list is free
// text, and Clean leaves it out.
func TestTheGuardCoversTheSettingsAndTheUpdate(t *testing.T) {
	for _, bad := range []string{
		`{"settings":{"service":"my-box.local"}}`,
		`{"settings":{"service_managed":"jane"}}`,
		`{"settings":{"update_channel":"nightly"}}`,
		`{"settings":{"auto_update":"yes"}}`,
		`{"settings":{"printers_followed":"two"}}`,
		`{"settings":{"hostname":"bench"}}`,
		`{"update":{"request_id":"not a uuid"}}`,
		`{"update":{"state":"exploded"}}`,
		`{"update":{"reason":"disk full at /home/jane"}}`,
		`{"update":{"to":"2.0 by jane"}}`,
		`{"update":{"error":"boom"}}`,
		`{"update":{"at":"yesterday"}}`,
	} {
		if len(FreeText([]byte(bad))) == 0 {
			t.Errorf("the guard let %s through", bad)
		}
	}
	dirty := Health{Version: "2.0.0", SentAt: "2026-12-14T16:00:01Z",
		Settings: &Settings{UpdateChannel: "stable", Service: "my-box", ServiceManaged: "jane", PrintersFollowed: -3},
		Update:   &UpdateReport{RequestID: "abc", State: "done", From: "2.0 by jane", To: "2.0.1", Reason: "disk full", At: "2026-12-14T16:00:00Z"}}
	got := Clean(dirty)
	if s := got.Settings; s.Service != ServiceOther || s.ServiceManaged != "" || s.PrintersFollowed != 0 {
		t.Errorf("settings %+v", s)
	}
	if u := got.Update; u.RequestID != "" || u.From != "" || u.To != "2.0.1" || u.Reason != "" {
		t.Errorf("update %+v", u)
	}
	raw, _ := json.Marshal(got)
	if bad := FreeText(raw); len(bad) > 0 {
		t.Errorf("free text after Clean: %v", bad)
	}
	if Clean(Health{Update: &UpdateReport{State: "exploded", At: "2026-12-14T16:00:00Z"}}).Update != nil {
		t.Error("an unknown state was kept")
	}
	if Clean(Health{Settings: &Settings{UpdateChannel: "nightly"}}).Settings != nil {
		t.Error("an unknown channel was sent")
	}
}

// Open lets an update's report go at once, past the debounce, but not
// after a 404 or within a 429's wait.
func TestAnUpdateReportGoesAtOnceUnlessTheServerSaidWait(t *testing.T) {
	s := NewSchedule()
	s.Done(at(0), "a", Outcome{Kind: Accepted})
	if s.Due(at(time.Second), "b") || !s.Open(at(time.Second)) {
		t.Error("an urgent report waits for the debounce")
	}
	s.Done(at(time.Second), "b", Outcome{Kind: Limited, RetryAfter: time.Minute})
	if s.Open(at(30 * time.Second)) {
		t.Error("open within a 429's wait")
	}
	s.Done(at(2*time.Minute), "b", Outcome{Kind: TooOld})
	if s.Open(at(time.Hour)) {
		t.Error("open after a 404")
	}
}
