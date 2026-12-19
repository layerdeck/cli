package watcher

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/slicercache"
)

// previewSession is a fake session that reads previews.
type previewSession struct {
	*fakeSession
	preview func(ctx context.Context, job driver.Job) (driver.Preview, error)
}

func (s *previewSession) Preview(ctx context.Context, job driver.Job) (driver.Preview, error) {
	return s.preview(ctx, job)
}

var plateImage = []byte("\x89PNG\r\n\x1a\nplate")

func plate() driver.Preview {
	return driver.Preview{PNG: plateImage, FilamentG: []float64{12.5, 0, 3}, Path: "/cache/Cube.gcode.3mf", Member: "Metadata/plate_1.png"}
}

const previewKey = "612345678"

func startedJob(r *rig) driver.Job {
	return driver.Job{
		Phase: driver.PhaseRunning, Key: previewKey, Name: "Cube", File: "/data/Metadata/plate_1.gcode",
		StartedAt: r.clock.Now(), Percent: intp(1), Mapping: []*int{intp(0), nil},
	}
}

func endedJob(r *rig) driver.Job {
	j := startedJob(r)
	j.Phase = driver.PhaseFinished
	return j
}

// previewRig is a rig whose sessions read previews with fetch, which it
// counts.
func previewRig(t *testing.T, fetch func(ctx context.Context, n int32, job driver.Job) (driver.Preview, error)) (*rig, *atomic.Int32) {
	t.Helper()
	r := newRig(t, printerConfig())
	calls := &atomic.Int32{}
	r.drv.preview = func(ctx context.Context, job driver.Job) (driver.Preview, error) {
		return fetch(ctx, calls.Add(1), job)
	}
	return r, calls
}

// start runs the rig and hands it the job's start in a full report.
func (r *rig) start() *fakeSession {
	r.t.Helper()
	r.run()
	s := r.session()
	s.events <- driver.Event{At: r.clock.Now(), Snapshot: true, TraysChanged: true, Trays: trays(driver.TrayLoaded), Job: startedJob(r)}
	return s
}

// items is the outbox's items of a kind.
func items(t *testing.T, store *outbox.Store, kind string) []*outbox.Item {
	t.Helper()
	var out []*outbox.Item
	for _, f := range store.Files() {
		item, err := outbox.ReadItem(f)
		if err != nil {
			t.Fatal(err)
		}
		if item.Kind == kind {
			out = append(out, item)
		}
	}
	return out
}

func TestAPreviewIsSavedAfterItsJobsStartAndFetchedOnce(t *testing.T) {
	var mu sync.Mutex
	var asked []driver.Job
	r, calls := previewRig(t, func(_ context.Context, _ int32, job driver.Job) (driver.Preview, error) {
		mu.Lock()
		asked = append(asked, job)
		mu.Unlock()
		return plate(), nil
	})
	s := r.start()
	eventually(t, "the preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	item := items(t, r.store, "preview")[0]
	if item.Key != printerID+"/"+previewKey || item.Group != printerID+"/"+previewKey || item.Method != http.MethodPut ||
		item.Path != "/v1/printers/"+printerID+"/jobs/"+previewKey+"/preview" || item.Label != "plate image of job "+previewKey {
		t.Fatalf("item = %+v", item)
	}
	if len(items(t, r.store, "event")) != 1 {
		t.Fatal("the start event is not in the outbox")
	}
	var body PreviewBody
	if err := json.Unmarshal(item.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Kind != "plate" || body.ContentType != "image/png" || body.DataB64 != base64.StdEncoding.EncodeToString(plateImage) ||
		!slices.Equal(body.FilamentG, []float64{12.5, 0, 3}) || len(body.Mapping) != 2 || *body.Mapping[0] != 0 || body.Mapping[1] != nil {
		t.Fatalf("body = %s", item.Body)
	}
	r.deliver(s, driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: endedJob(r)})
	r.w.previews.wait()
	mu.Lock()
	defer mu.Unlock()
	if calls.Load() != 1 || asked[0].Key != previewKey || asked[0].Name != "Cube" || asked[0].File != "/data/Metadata/plate_1.gcode" {
		t.Fatalf("%d fetches, asked %+v", calls.Load(), asked)
	}
	if len(r.srv.seen(http.MethodPut, "/preview")) != 0 {
		t.Fatal("the watcher sent a saved preview itself; the outbox sends it")
	}
}

func TestAPreviewTheOutboxCannotKeepIsSentFromMemory(t *testing.T) {
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.store.MaxPreview = 100
	r.start()
	eventually(t, "the preview sent", func() bool { return len(r.srv.seen(http.MethodPut, "/preview")) == 1 })
	got := r.srv.seen(http.MethodPut, "/preview")[0]
	if got.Path != "/v1/printers/"+printerID+"/jobs/"+previewKey+"/preview" || got.Token != "Bearer tok" ||
		got.Body["data_b64"] != base64.StdEncoding.EncodeToString(plateImage) {
		t.Fatalf("request = %+v", got)
	}
	if len(items(t, r.store, "preview")) != 0 {
		t.Fatal("a preview over the cap was kept")
	}
}

func TestAPreviewSentFromMemoryWaitsAndIsDroppedAfterFiveTries(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.store.MaxPreview = 100
	status := &atomic.Int32{}
	status.Store(http.StatusNotFound) // the print is not recorded yet
	r.srv.setAnswer(func(req request) (int, string) {
		if strings.HasSuffix(req.Path, "/preview") {
			return int(status.Load()), `{}`
		}
		return http.StatusOK, `{}`
	})
	puts := func() int { return len(r.srv.seen(http.MethodPut, "/preview")) }
	waitFor := func(n int, after time.Duration) {
		t.Helper()
		r.clock.add(after - time.Second)
		time.Sleep(50 * time.Millisecond)
		if got := puts(); got != n-1 {
			t.Fatalf("%d tries before %s passed, want %d", got, after, n-1)
		}
		r.clock.add(time.Second)
		eventually(t, "the next try", func() bool { return puts() == n })
	}
	r.start()
	eventually(t, "the first try", func() bool { return puts() == 1 })
	status.Store(http.StatusTooManyRequests)
	waitFor(2, retryDelay) // after a 404
	status.Store(http.StatusInternalServerError)
	waitFor(3, 120*time.Second) // the 429's Retry-After
	waitFor(4, retryDelay)
	waitFor(5, retryDelay)
	r.clock.add(10 * time.Minute)
	time.Sleep(50 * time.Millisecond)
	if puts() != 5 || !strings.Contains(logs.String(), "plate preview of job "+previewKey+" not delivered after 5 tries; dropped") {
		t.Fatalf("%d tries; log:\n%s", puts(), logs.String())
	}
}

func TestAPreviewTheServerRefusesIsDropped(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.store.MaxPreview = 100
	r.srv.setAnswer(func(req request) (int, string) {
		if strings.HasSuffix(req.Path, "/preview") {
			return http.StatusUnprocessableEntity, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.start()
	eventually(t, "the try", func() bool { return len(r.srv.seen(http.MethodPut, "/preview")) == 1 })
	r.clock.add(10 * time.Minute)
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen(http.MethodPut, "/preview")); n != 1 ||
		!strings.Contains(logs.String(), "the server refused the plate preview of job "+previewKey+" (422)") {
		t.Fatalf("%d tries; log:\n%s", n, logs.String())
	}
}

// A preview waits for its job's events: while the start event cannot be
// saved or sent, the preview is not sent either.
func TestAPreviewWaitsForItsJobsEvents(t *testing.T) {
	r, calls := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.breakStore()
	up := &atomic.Bool{}
	r.srv.setAnswer(func(req request) (int, string) {
		if strings.HasSuffix(req.Path, "/print-events") && !up.Load() {
			return http.StatusServiceUnavailable, `{}`
		}
		return http.StatusOK, `{}`
	})
	r.start()
	eventually(t, "the fetch", func() bool { return calls.Load() == 1 })
	r.w.previews.wait()
	time.Sleep(50 * time.Millisecond)
	if n := len(r.srv.seen(http.MethodPut, "/preview")); n != 0 {
		t.Fatalf("%d previews sent before the start event", n)
	}
	up.Store(true)
	r.clock.add(retryDelay)
	eventually(t, "the preview sent", func() bool { return len(r.srv.seen(http.MethodPut, "/preview")) == 1 })
	all := r.srv.all()
	event := slices.IndexFunc(all, func(q request) bool {
		return strings.HasSuffix(q.Path, "/print-events") && q.Body["state"] == "started" && up.Load()
	})
	preview := slices.IndexFunc(all, func(q request) bool { return strings.HasSuffix(q.Path, "/preview") })
	if event < 0 || preview < event {
		t.Fatalf("requests out of order: %+v", all)
	}
}

func TestAFailedFetchIsTriedOnceMoreWhenTheJobEnds(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r, calls := previewRig(t, func(_ context.Context, n int32, _ driver.Job) (driver.Preview, error) {
		if n == 1 {
			return driver.Preview{}, errors.New("ftps dial: connection refused")
		}
		return plate(), nil
	})
	s := r.start()
	eventually(t, "the first fetch", func() bool { return calls.Load() == 1 })
	r.w.previews.wait()
	if len(items(t, r.store, "preview")) != 0 {
		t.Fatal("a failed fetch saved a preview")
	}
	r.deliver(s, driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: endedJob(r)})
	eventually(t, "the preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	if calls.Load() != 2 {
		t.Fatalf("%d fetches", calls.Load())
	}
	warned := strings.Count(logs.String(), "WARNING 01P00A000000001: plate preview")
	if warned != 1 || !strings.Contains(logs.String(),
		"plate preview of job "+previewKey+" not read: ftps dial: connection refused; trying once more when the job ends") {
		t.Fatalf("%d warnings; log:\n%s", warned, logs.String())
	}
}

func TestAPanicInAFetchDoesNotStopTheWatcher(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r, calls := previewRig(t, func(_ context.Context, n int32, _ driver.Job) (driver.Preview, error) {
		if n == 1 {
			panic("boom")
		}
		return plate(), nil
	})
	s := r.start()
	eventually(t, "the first fetch", func() bool { return calls.Load() == 1 })
	r.w.previews.wait()
	r.deliver(s, driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: endedJob(r)})
	eventually(t, "the preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	select {
	case err := <-r.done:
		t.Fatalf("Run returned %v", err)
	default:
	}
	if !strings.Contains(logs.String(), "the plate preview fetch of job "+previewKey+" panicked (string)") {
		t.Fatalf("log:\n%s", logs.String())
	}
}

func TestPreviewsAreOffWithAMSPreviewFalse(t *testing.T) {
	r, calls := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.w.deps.NoPreviews = true
	s := r.start()
	r.deliver(s, driver.Event{At: r.clock.Now(), Trays: trays(driver.TrayLoaded), Job: endedJob(r)})
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("%d fetches with previews off", calls.Load())
	}

	off := false
	set := &Set{Driver: newFakeDriver()}
	on := set.Workers(config.Config{Printers: []config.Printer{printerConfig()}})
	none := set.Workers(config.Config{Printers: []config.Printer{printerConfig()}, AMSPreview: &off})
	if on[0].(*Watcher).deps.NoPreviews || !none[0].(*Watcher).deps.NoPreviews || on[0].Fingerprint() == none[0].Fingerprint() {
		t.Fatal("ams_preview false turns previews off and restarts the watchers")
	}
}

func TestAFetchEndsWithTheWatcher(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	r, calls := previewRig(t, func(ctx context.Context, _ int32, _ driver.Job) (driver.Preview, error) {
		<-ctx.Done()
		return driver.Preview{}, ctx.Err()
	})
	r.start()
	eventually(t, "the fetch", func() bool { return calls.Load() == 1 })
	if err := r.stop(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { r.w.previews.wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the fetch outlived the watcher")
	}
	if strings.Contains(logs.String(), "plate preview") {
		t.Fatalf("a stopped fetch was logged:\n%s", logs.String())
	}
}

func TestThePreviewBody(t *testing.T) {
	for _, c := range []struct {
		preview driver.Preview
		mapping []*int
		want    string
	}{
		{plate(), []*int{intp(0), nil},
			`{"kind":"plate","content_type":"image/png","data_b64":"iVBORw0KGgpwbGF0ZQ==","filament_g":[12.5,0,3],"mapping":[0,null]}`},
		{driver.Preview{FilamentG: []float64{4.5}}, []*int{intp(1)}, `{"filament_g":[4.5],"mapping":[1]}`},
		{driver.Preview{PNG: plateImage}, []*int{intp(1)}, `{"kind":"plate","content_type":"image/png","data_b64":"iVBORw0KGgpwbGF0ZQ=="}`},
		{driver.Preview{PNG: plateImage, Kind: "rendered", ContentType: "image/png", FilamentG: []float64{19.87}}, []*int{intp(2)},
			`{"kind":"rendered","content_type":"image/png","data_b64":"iVBORw0KGgpwbGF0ZQ==","filament_g":[19.87],"mapping":[2]}`},
		{driver.Preview{PNG: plateImage, Kind: "rendered", Match: driver.MatchName, GCodeHash: "ab12"}, nil,
			`{"kind":"rendered","content_type":"image/png","data_b64":"iVBORw0KGgpwbGF0ZQ==","match":"name","gcode_hash":"ab12"}`},
		{driver.Preview{FilamentG: []float64{4.5}, Match: driver.MatchFile}, nil, `{"filament_g":[4.5]}`},
	} {
		got, err := json.Marshal(previewBody(c.preview, c.mapping))
		if err != nil || string(got) != c.want {
			t.Errorf("body = %s (%v), want %s", got, err, c.want)
		}
	}
}

func TestTheFetcherFetchesAJobAtMostTwice(t *testing.T) {
	f := newPreviewFetcher("01P00A000000001")
	var calls atomic.Int32
	fail := func(context.Context) (driver.Preview, error) {
		calls.Add(1)
		return driver.Preview{}, errors.New("refused")
	}
	ok := func(context.Context) (driver.Preview, error) { calls.Add(1); return plate(), nil }
	ctx := context.Background()
	if !f.schedule(ctx, "1", fail, nil) {
		t.Fatal("the first attempt did not start")
	}
	f.wait()
	if !f.schedule(ctx, "1", fail, nil) {
		t.Fatal("the second attempt did not start")
	}
	f.wait()
	if f.schedule(ctx, "1", ok, nil) || calls.Load() != 2 || len(f.ready(time.Now())) != 0 {
		t.Fatalf("a third attempt: %d calls", calls.Load())
	}
	if !f.schedule(ctx, "2", ok, nil) {
		t.Fatal("job 2 did not start")
	}
	f.wait()
	if f.schedule(ctx, "2", ok, nil) {
		t.Fatal("a job whose body waits was fetched again")
	}
	now := time.Now()
	f.later("2", 30*time.Second, now)
	if len(f.ready(now)) != 0 || len(f.ready(now.Add(31*time.Second))) != 1 {
		t.Fatal("later did not hold the upload")
	}
	f.sent("2")
	if len(f.ready(now.Add(time.Hour))) != 0 || f.schedule(ctx, "2", ok, nil) {
		t.Fatal("a sent preview came back")
	}
}

func TestTheFetcherRemembersFiftyJobs(t *testing.T) {
	f := newPreviewFetcher("01P00A000000001")
	ok := func(context.Context) (driver.Preview, error) { return plate(), nil }
	for i := range previewJobs + 1 {
		f.schedule(context.Background(), string(rune('A'+i)), ok, nil)
		f.wait()
	}
	ready := f.ready(time.Now())
	if len(ready) != previewJobs || ready[0].key != "B" {
		t.Fatalf("%d remembered, oldest %q", len(ready), ready[0].key)
	}
}

// Run ends the fetches it started before it returns: a fetch blocked on
// the printer is told the watcher's context ended, and Run waits for it.
// The fetch here takes a moment more to end, so a Run that did not wait
// would return first.
func TestRunEndsItsFetchesBeforeItReturns(t *testing.T) {
	started := make(chan struct{})
	var over atomic.Bool
	r, _ := previewRig(t, func(ctx context.Context, _ int32, _ driver.Job) (driver.Preview, error) {
		close(started)
		<-ctx.Done()
		release := make(chan struct{})
		time.AfterFunc(100*time.Millisecond, func() { close(release) })
		<-release
		over.Store(true)
		return driver.Preview{}, ctx.Err()
	})
	r.start()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no fetch")
	}
	r.cancel()
	r.cancel = nil
	select {
	case err := <-r.done:
		if err != nil {
			t.Fatalf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return while a fetch was ending")
	}
	if !over.Load() {
		t.Fatal("Run returned before its fetch ended")
	}
}

func TestLocalPreviewFallbackWhenFTPSFails(t *testing.T) {
	var localCalls atomic.Int32
	r, ftpsCalls := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) {
		return driver.Preview{}, errors.New("the job's 3MF is not on the printer")
	})
	r.w.deps.LocalPreview = func(_ context.Context, job driver.Job) (driver.Preview, error) {
		localCalls.Add(1)
		if job.Name != "Cube" || job.File != "/data/Metadata/plate_1.gcode" {
			t.Errorf("local job = %+v", job)
		}
		return driver.Preview{
			PNG:       plateImage,
			Kind:      "rendered",
			FilamentG: []float64{19.87},
			Path:      "/tmp/bamboo_model/Wed_Dec_16/20_28_30#1#1/Metadata/.1.0.gcode",
			Member:    "toolpath",
		}, nil
	}
	r.start()
	eventually(t, "fallback preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	var body PreviewBody
	if err := json.Unmarshal(items(t, r.store, "preview")[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Kind != "rendered" || !slices.Equal(body.FilamentG, []float64{19.87}) || len(body.Mapping) != 2 {
		t.Fatalf("body = %+v", body)
	}
	if ftpsCalls.Load() != 1 || localCalls.Load() != 1 {
		t.Fatalf("ftps=%d local=%d, want 1, 1", ftpsCalls.Load(), localCalls.Load())
	}
}

// When neither the printer nor this computer has the job, the log says why
// for each.
func TestAPreviewNeitherSourceHadNamesBoth(t *testing.T) {
	logs := &lockedLog{}
	t.Cleanup(logx.SetOutput(logs))
	printerErr := errors.New("the job's 3MF is not on the printer")
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) {
		return driver.Preview{}, printerErr
	})
	r.w.deps.LocalPreview = func(context.Context, driver.Job) (driver.Preview, error) {
		return driver.Preview{}, slicercache.ErrNotFound
	}
	r.start()
	eventually(t, "the miss logged", func() bool { return strings.Contains(logs.String(), "not read:") })
	r.w.previews.wait()
	want := "plate preview of job " + previewKey + " not read: from the printer: the job's 3MF is not on the printer. " +
		"From this computer: no slice of the job in this computer's Bambu Studio or OrcaSlicer temp folder " +
		"(only a job sliced here, with the slicer still open, is there); trying once more when the job ends"
	if !strings.Contains(logs.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, logs.String())
	}
}

func TestASourcesErrorKeepsBothCauses(t *testing.T) {
	printerErr := errors.New("ftps dial: connection refused")
	err := error(&sourcesError{printer: printerErr, local: slicercache.ErrNotFound})
	if !errors.Is(err, printerErr) || !errors.Is(err, slicercache.ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

func TestLocalPreviewIsNotCalledWhenFTPSSucceeds(t *testing.T) {
	var localCalls atomic.Int32
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.w.deps.LocalPreview = func(context.Context, driver.Job) (driver.Preview, error) {
		localCalls.Add(1)
		return plate(), nil
	}
	r.start()
	eventually(t, "preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	if localCalls.Load() != 0 {
		t.Fatalf("local preview called %d times when FTPS succeeded", localCalls.Load())
	}
}

// Growth frames read with a job's preview are saved for PUT .../frames
// beside the preview, each in its own outbox item; a preview without them
// saves none.
func TestGrowthFramesReadWithThePreviewAreSavedForTheirOwnPut(t *testing.T) {
	strip := []byte("\x89PNG\r\n\x1a\nframes")
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) {
		p := plate()
		p.Frames = &driver.Frames{PNG: strip, Size: 256, Layers: []int{25, 50}, TotalLayers: 50}
		p.Match, p.GCodeHash = driver.MatchLayers, "ab12"
		return p, nil
	})
	r.start()
	eventually(t, "the frames saved", func() bool { return len(items(t, r.store, "frames")) == 1 })
	item := items(t, r.store, "frames")[0]
	if item.Path != "/v1/printers/"+printerID+"/jobs/"+previewKey+"/frames" || item.Method != http.MethodPut ||
		item.Group != printerID+"/"+previewKey || item.Label != "growth frames of job "+previewKey {
		t.Fatalf("item = %+v", item)
	}
	var body FramesBody
	if err := json.Unmarshal(item.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.ContentType != "image/png" || body.DataB64 != base64.StdEncoding.EncodeToString(strip) || body.FrameSize != 256 ||
		!slices.Equal(body.Layers, []int{25, 50}) || body.TotalLayers != 50 || body.Match != driver.MatchLayers || body.GCodeHash != "ab12" {
		t.Fatalf("body = %s", item.Body)
	}
	if len(items(t, r.store, "preview")) != 1 {
		t.Fatal("the preview is not saved beside the frames")
	}
}

func TestAPreviewWithoutFramesSavesNoFrames(t *testing.T) {
	r, _ := previewRig(t, func(context.Context, int32, driver.Job) (driver.Preview, error) { return plate(), nil })
	r.start()
	eventually(t, "the preview saved", func() bool { return len(items(t, r.store, "preview")) == 1 })
	// The frames are kept before the preview is, so one flush saves both.
	if n := len(items(t, r.store, "frames")); n != 0 {
		t.Fatalf("%d frames items", n)
	}
}
