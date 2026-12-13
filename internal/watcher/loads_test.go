package watcher

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// loadAt is a finished load into slot 1 (AMS unit 0) from no tray.
func loadAt(at time.Time) driver.Load {
	return driver.Load{
		Slot: 1, Unit: intp(0), At: at,
		Filament: driver.Filament{Material: "PETG", ColourHex: "00AE42FF", FilamentID: "GFG99", TrayUUID: strings.Repeat("0", 32), TagUID: strings.Repeat("0", 16)},
	}
}

func finished(loads ...driver.Load) driver.LoadReport { return driver.LoadReport{Finished: loads} }

func bodyJSON(t *testing.T, b LoadBody) map[string]any {
	t.Helper()
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// The body of POST /v1/printers/{id}/filament-loads is Python's
// LoadDetector._event: each tray field cut to the server's length,
// previous_slot only when known, ams_unit only for an AMS slot.
func TestALoadBodyIsPythons(t *testing.T) {
	at := time.Unix(1764500017, 900_000_000).UTC()
	load := driver.Load{
		Extruder: 1, Slot: 17, PreviousSlot: intp(0), Unit: intp(129), At: at,
		Filament: driver.Filament{
			Material: strings.Repeat("M", 41), Name: strings.Repeat("ü", 101), ColourHex: "00AE42FF00",
			FilamentID: strings.Repeat("F", 21), TrayUUID: strings.Repeat("U", 33), TagUID: strings.Repeat("T", 21),
		},
	}
	var s loadSettler
	bodies := s.observe(finished(load), at)
	bodies = append(bodies, s.tick(at.Add(loadSettle), false)...)
	if len(bodies) != 1 {
		t.Fatalf("bodies = %+v", bodies)
	}
	want := map[string]any{
		"load_key": "17@2940833", "slot": float64(17), "extruder": float64(1), "occurred_at": "2025-11-30T10:53:37Z",
		"previous_slot": float64(0), "ams_unit": float64(129),
		"tray": map[string]any{
			"material": strings.Repeat("M", 40), "name": strings.Repeat("ü", 100), "colour_hex": "00AE42FF0",
			"filament_id": strings.Repeat("F", 20), "tray_uuid": strings.Repeat("U", 32), "tag_uid": strings.Repeat("T", 20),
		},
	}
	if got := bodyJSON(t, bodies[0]); !sameJSON(t, mustJSON(t, got), mustJSON(t, want)) {
		t.Fatalf("body = %v\nwant   %v", got, want)
	}

	external := driver.Load{Slot: 254, At: at, Filament: driver.Filament{Material: "TPU"}}
	got := bodyJSON(t, loadBody(external))
	if _, ok := got["ams_unit"]; ok {
		t.Fatalf("an external holder has no AMS unit: %v", got)
	}
	if _, ok := got["previous_slot"]; ok {
		t.Fatalf("no previous slot was known: %v", got)
	}
	if got["load_key"] != "254@2940833" {
		t.Fatalf("key = %v", got["load_key"])
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestALoadWaitsItsSettleTime(t *testing.T) {
	t0 := time.Unix(1764500000, 0).UTC()
	var s loadSettler
	if got := s.observe(finished(loadAt(t0)), t0); len(got) != 0 {
		t.Fatalf("at once: %+v", got)
	}
	if got := s.tick(t0.Add(loadSettle-time.Second), false); len(got) != 0 {
		t.Fatalf("before the settle time: %+v", got)
	}
	if got := s.tick(t0.Add(loadSettle), false); len(got) != 1 || got[0].Slot != 1 {
		t.Fatalf("after it: %+v", got)
	}
	if got := s.tick(t0.Add(time.Hour), false); len(got) != 0 {
		t.Fatalf("reported twice: %+v", got)
	}
}

// Firmware that says PREPARE late: the load finished, then the job showed
// up. The job loaded its own filament.
func TestAJobStartingWhileTheLoadSettlesClaimsIt(t *testing.T) {
	t0 := time.Unix(1764500000, 0).UTC()
	var s loadSettler
	s.observe(finished(loadAt(t0)), t0)
	if got := s.observe(driver.LoadReport{InJob: true}, t0.Add(5*time.Second)); len(got) != 0 {
		t.Fatalf("claimed: %+v", got)
	}
	if got := s.tick(t0.Add(time.Minute), false); len(got) != 0 {
		t.Fatalf("after the job: %+v", got)
	}
	// So does a job still on at a tick.
	s.observe(finished(loadAt(t0)), t0)
	if got := s.tick(t0.Add(loadSettle), true); len(got) != 0 {
		t.Fatalf("tick in a job: %+v", got)
	}
}

func TestTheKeyBucketsByTime(t *testing.T) {
	t0 := time.Unix(1764500000, 0).UTC()
	a, b := loadBody(loadAt(t0)), loadBody(loadAt(t0.Add(time.Second)))
	if a.LoadKey != b.LoadKey || a.LoadKey != "1@2940833" {
		t.Fatalf("keys = %q, %q", a.LoadKey, b.LoadKey)
	}
	edge := time.Unix(2940834*600, 0)
	if loadBody(loadAt(edge.Add(-time.Second))).LoadKey == loadBody(loadAt(edge)).LoadKey {
		t.Fatal("two buckets gave one key")
	}
}

func TestResetForgetsASettlingLoad(t *testing.T) {
	t0 := time.Unix(1764500000, 0).UTC()
	var s loadSettler
	s.observe(finished(loadAt(t0)), t0)
	s.reset()
	if got := s.tick(t0.Add(time.Hour), false); len(got) != 0 {
		t.Fatalf("after reset: %+v", got)
	}
}

func idle(r *rig, loads driver.LoadReport) driver.Event {
	return driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: driver.Job{Phase: driver.PhaseIdle}, Loads: loads}
}

func TestALoadIsSavedInTheOutboxOnceItSettles(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	eventually(t, "the first sync", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	r.deliver(s, idle(r, finished(loadAt(r.clock.Now()))))
	r.clock.add(loadSettle - time.Second)
	time.Sleep(50 * time.Millisecond)
	if files := r.store.Files(); len(files) != 0 {
		t.Fatalf("saved before the settle time: %v", files)
	}
	r.clock.add(time.Second)
	select {
	case <-r.wakes:
	case <-time.After(5 * time.Second):
		t.Fatal("the outbox was not woken")
	}
	files := r.store.Files()
	if len(files) != 1 {
		t.Fatalf("outbox = %v", files)
	}
	item, err := outbox.ReadItem(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if item.Kind != "load" || item.Key != printerID+"/1@2940833" || item.Group != printerID+"/loads" ||
		item.Method != http.MethodPost || item.Path != "/v1/printers/"+printerID+"/filament-loads" ||
		item.Label != "filament load into slot 1" {
		t.Fatalf("item = %+v", item)
	}
	var body map[string]any
	if err := json.Unmarshal(item.Body, &body); err != nil || body["load_key"] != "1@2940833" || body["ams_unit"] != float64(0) {
		t.Fatalf("body = %s (%v)", item.Body, err)
	}
	if len(r.srv.seen("POST", "/filament-loads")) != 0 {
		t.Fatal("the watcher sent a saved load itself; the outbox sends it")
	}
}

// Python's flush_loads: a load the outbox cannot hold is sent once from
// memory, and dropped when that fails (the next weighing finds the
// filament anyway).
func TestALoadTheOutboxCannotTakeIsSentOnceAndDroppedOnFailure(t *testing.T) {
	r := newRig(t, printerConfig())
	r.breakStore()
	r.srv.setAnswer(func(req request) (int, string) {
		if strings.HasSuffix(req.Path, "/filament-loads") {
			return http.StatusServiceUnavailable, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	r.deliver(s, idle(r, finished(loadAt(r.clock.Now()))))
	r.clock.add(loadSettle)
	eventually(t, "the load sent from memory", func() bool { return len(r.srv.seen("POST", "/filament-loads")) == 1 })
	if got := r.srv.seen("POST", "/filament-loads")[0]; got.Body["slot"] != float64(1) || got.Token != "Bearer tok" {
		t.Fatalf("request = %+v", got)
	}
	r.clock.add(time.Hour)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen("POST", "/filament-loads")); n != 1 {
		t.Fatalf("%d sends; a failed load is dropped", n)
	}
}

func TestALoadDuringAJobIsLeftToTheJob(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	r.deliver(s, idle(r, finished(loadAt(r.clock.Now()))))
	r.clock.add(5 * time.Second)
	job := driver.Job{Phase: driver.PhasePreparing, Key: "8", StartedAt: r.clock.Now()}
	r.deliver(s, driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: job, Loads: driver.LoadReport{InJob: true}})
	r.clock.add(time.Minute)
	time.Sleep(50 * time.Millisecond)
	for _, f := range r.store.Files() {
		if item, err := outbox.ReadItem(f); err == nil && item.Kind == "load" {
			t.Fatalf("a load the job claimed was saved: %+v", item)
		}
	}
	if len(r.srv.seen("POST", "/filament-loads")) != 0 {
		t.Fatal("a load the job claimed was sent")
	}
}

// Python resets its detector on each connect: a load still settling when
// the connection ends is not reported.
func TestANewSessionForgetsASettlingLoad(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	r.deliver(s, idle(r, finished(loadAt(r.clock.Now()))))
	s.end(driver.ErrResnapshot)
	s = r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded)}
	r.deliver(s, idle(r, driver.LoadReport{}))
	r.clock.add(time.Minute)
	time.Sleep(50 * time.Millisecond)
	if files := r.store.Files(); len(files) != 0 {
		t.Fatalf("outbox = %v", files)
	}
	if len(r.srv.seen("POST", "/filament-loads")) != 0 {
		t.Fatal("a load from the last session was sent")
	}
}

// The tray report carries the printer's firmware as device.firmware when
// the driver knows it (docs/contracts/ams-sync.md, "The printer's device
// facts"), and no device when it does not.
func TestTheTrayReportCarriesTheFirmware(t *testing.T) {
	r := newRig(t, printerConfig())
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded), Firmware: "01.01.00.00"}
	eventually(t, "a tray report", func() bool { return len(r.srv.seen("POST", "/ams")) == 1 })
	device, _ := r.srv.seen("POST", "/ams")[0].Body["device"].(map[string]any)
	if len(device) != 1 || device["firmware"] != "01.01.00.00" {
		t.Fatalf("device = %v", r.srv.seen("POST", "/ams")[0].Body["device"])
	}
}
