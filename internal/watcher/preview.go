package watcher

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/slicercache"
	"github.com/layerdeck/cli/internal/telemetry"
)

const (
	// previewAttempts is how often a job's preview is fetched: at its
	// start, and once more at its end when that failed.
	previewAttempts = 2
	// previewUploadTries is how often a preview sent from memory is tried
	// before it is dropped.
	previewUploadTries = 5
	// previewJobs is how many jobs the fetcher remembers.
	previewJobs = 50
)

// PreviewBody is the body of PUT /v1/printers/{id}/jobs/{task}/preview
// (docs/contracts/print-events.md in layerdeck/material): the plate image
// in the shape the print hook sends one in, and the grams of the job's
// plate with the job's mapping. A job with grams and no image sends the
// grams alone.
type PreviewBody struct {
	Kind        string    `json:"kind,omitempty"`
	ContentType string    `json:"content_type,omitempty"`
	DataB64     string    `json:"data_b64,omitempty"`
	FilamentG   []float64 `json:"filament_g,omitempty"`
	Mapping     []*int    `json:"mapping,omitempty"`
	// Match is how surely the image is the job's (driver.MatchFile and so
	// on): the server keeps the best one several bridges send.
	Match string `json:"match,omitempty"`
	// GCodeHash names the G-code the image came from (the print hook's
	// gcode_hash), when the bridge read it whole.
	GCodeHash string `json:"gcode_hash,omitempty"`
}

// FramesBody is the body of PUT /v1/printers/{id}/jobs/{task}/frames: the
// job's print drawn as it grows, frame_size × frame_size frames stacked in
// one PNG, frame i showing the print up to layer layers[i].
type FramesBody struct {
	ContentType string `json:"content_type"`
	DataB64     string `json:"data_b64"`
	FrameSize   int    `json:"frame_size"`
	Layers      []int  `json:"layers"`
	TotalLayers int    `json:"total_layers"`
	// Match and GCodeHash are the preview's: the frames are drawn from the
	// same file.
	Match     string `json:"match,omitempty"`
	GCodeHash string `json:"gcode_hash,omitempty"`
}

func framesBody(f *driver.Frames, match, hash string) *FramesBody {
	if f == nil || len(f.PNG) == 0 || len(f.Layers) < 2 {
		return nil
	}
	return &FramesBody{ContentType: "image/png", DataB64: base64.StdEncoding.EncodeToString(f.PNG),
		FrameSize: f.Size, Layers: f.Layers, TotalLayers: f.TotalLayers, Match: match, GCodeHash: hash}
}

// previewBody is the body for what the printer or local slicer cache gave
// (Python's _fetch_preview): the mapping goes only with grams.
func previewBody(p driver.Preview, mapping []*int) *PreviewBody {
	b := &PreviewBody{}
	if len(p.PNG) > 0 {
		kind := p.Kind
		if kind == "" {
			kind = "plate"
		}
		ct := p.ContentType
		if ct == "" {
			ct = "image/png"
		}
		b.Kind, b.ContentType, b.DataB64 = kind, ct, base64.StdEncoding.EncodeToString(p.PNG)
		b.Match, b.GCodeHash = p.Match, p.GCodeHash
	}
	if len(p.FilamentG) > 0 {
		b.FilamentG = p.FilamentG
		if len(mapping) > 0 {
			b.Mapping = mapping
		}
	}
	return b
}

// previewFetcher fetches each job's plate preview at most twice, each on a
// goroutine of its own so the event loop never waits on the printer, and
// keeps the body until it is saved or sent (Python 1.6.13's
// PreviewFetcher). It is the watcher's, so it outlives a session, but not
// Run, which waits for its fetches. A fetch that fails or panics is
// logged, never raised.
type previewFetcher struct {
	serial string // for the log
	what   string // for the log: "plate preview"
	// fetched, when set, is told each preview read, on the fetch's
	// goroutine (the frames go to a store of their own).
	fetched func(key string, p driver.Preview)
	mu      sync.Mutex
	jobs    map[string]*previewJob
	order   []string // keys, oldest first
	wg      sync.WaitGroup
}

type previewJob struct {
	attempts int
	running  bool
	body     any // *PreviewBody or *FramesBody
	done     bool
	tries    int
	next     time.Time
}

// readyPreview is a body waiting to be saved or sent.
type readyPreview struct {
	key  string
	body any
}

func newPreviewFetcher(serial string) *previewFetcher {
	return &previewFetcher{serial: serial, what: "plate preview", jobs: map[string]*previewJob{}}
}

// job is the state of key, made when it is new; the oldest job is
// forgotten past previewJobs. The caller holds mu.
func (f *previewFetcher) job(key string) *previewJob {
	j := f.jobs[key]
	if j == nil {
		j = &previewJob{}
		f.jobs[key] = j
		f.order = append(f.order, key)
		for len(f.order) > previewJobs {
			delete(f.jobs, f.order[0])
			f.order = f.order[1:]
		}
	}
	return j
}

// schedule starts a fetch of key's preview unless one is running, one
// succeeded, its body waits, or both attempts are spent; true when one
// started. The fetch gets ctx, and its body carries mapping with grams.
func (f *previewFetcher) schedule(ctx context.Context, key string, fetch func(context.Context) (driver.Preview, error), mapping []*int) bool {
	f.mu.Lock()
	j := f.job(key)
	if j.running || j.done || j.body != nil || j.attempts >= previewAttempts {
		f.mu.Unlock()
		return false
	}
	j.attempts++
	j.running = true
	attempt := j.attempts
	f.mu.Unlock()
	f.wg.Go(func() { f.run(ctx, key, fetch, mapping, attempt) })
	return true
}

func (f *previewFetcher) run(ctx context.Context, key string, fetch func(context.Context) (driver.Preview, error), mapping []*int, attempt int) {
	var body *PreviewBody
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				telemetry.Capture("printer", r)
				err = logx.Recovered("the plate preview fetch of job "+key, r)
			}
		}()
		got, err := fetch(ctx)
		if err != nil {
			return err
		}
		logx.Infof("%s: plate preview: %s from %s, %d bytes", f.serial, got.Member, got.Path, len(got.PNG))
		body = previewBody(got, mapping)
		if f.fetched != nil {
			f.fetched(key, got)
		}
		return nil
	}()
	switch {
	case err == nil, ctx.Err() != nil: // the watcher stopped: nothing to tell
	case attempt == 1:
		logx.Warnf("%s: plate preview of job %s not read: %v; trying once more when the job ends", f.serial, key, err)
	default:
		logx.Infof("%s: plate preview of job %s not read: %v", f.serial, key, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.job(key)
	j.running = false
	if body != nil {
		j.body = body
	}
}

// put keeps body to send for key, unless key's was sent already.
func (f *previewFetcher) put(key string, body any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if j := f.job(key); !j.done {
		j.body = body
	}
}

// ready is every body due at now, oldest job first.
func (f *previewFetcher) ready(now time.Time) []readyPreview {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []readyPreview
	for _, key := range f.order {
		if j := f.jobs[key]; j.body != nil && !j.done && !now.Before(j.next) {
			out = append(out, readyPreview{key: key, body: j.body})
		}
	}
	return out
}

// sent marks key's preview delivered (or saved): it is never fetched or
// sent again.
func (f *previewFetcher) sent(key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.job(key)
	j.done, j.body = true, nil
}

// drop gives up on key's preview.
func (f *previewFetcher) drop(key string) { f.sent(key) }

// later tries key's upload again after d; it is dropped after
// previewUploadTries.
func (f *previewFetcher) later(key string, d time.Duration, now time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	j := f.job(key)
	j.tries++
	j.next = now.Add(d)
	if j.tries >= previewUploadTries {
		logx.Warnf("%s: %s of job %s not delivered after %d tries; dropped", f.serial, f.what, key, j.tries)
		j.done, j.body = true, nil
	}
}

// wait returns once no fetch runs.
func (f *previewFetcher) wait() { f.wg.Wait() }

// schedulePreview starts the fetch of a job event's preview, when the
// session reads previews and the event names its job. When the printer has no
// 3MF over FTPS, it falls back to LocalPreview (the local slicer cache).
func (w *Watcher) schedulePreview(ctx context.Context, e JobEvent) {
	if w.previewer == nil || e.TaskID == "" {
		return
	}
	pv := w.previewer
	local := w.deps.LocalPreview
	job := driver.Job{Key: e.TaskID, Name: e.SubtaskName, File: e.GcodeFile}
	if w.lastJob.Key == e.TaskID {
		job.TotalLayers = w.lastJob.TotalLayers
	}
	w.previews.schedule(ctx, e.TaskID, func(ctx context.Context) (driver.Preview, error) {
		got, err := pv.Preview(ctx, job)
		if err == nil || ctx.Err() != nil || local == nil {
			return got, err
		}
		fallback, lerr := local(ctx, job)
		if lerr == nil {
			return fallback, nil
		}
		return driver.Preview{}, &sourcesError{printer: err, local: lerr}
	}, e.Mapping)
}

// sourcesError is a preview that neither the printer nor the local slicer
// cache had, with why each failed, so the log says which to fix.
type sourcesError struct {
	printer, local error
}

func (e *sourcesError) Error() string {
	local := e.local.Error()
	if errors.Is(e.local, slicercache.ErrNotFound) {
		local = "no slice of the job in this computer's Bambu Studio or OrcaSlicer temp folder " +
			"(only a job sliced here, with the slicer still open, is there)"
	}
	return "from the printer: " + e.printer.Error() + ". From this computer: " + local
}

func (e *sourcesError) Unwrap() []error { return []error{e.printer, e.local} }

// flushPreviews saves each preview and set of growth frames read so far in
// the outbox, once its job's events have left w.pending for the outbox, so
// the outbox sends them first (Python's flush_previews). One the outbox
// cannot take (too big, or the folder cannot be written) is sent from
// memory: a 429 waits its Retry-After, a 5xx, 401, 404 (the print not
// recorded yet) or a network error waits retryDelay, another refusal drops
// it.
func (w *Watcher) flushPreviews(ctx context.Context) {
	if !w.flushUploads(ctx, w.previews, "preview", "plate preview", "plate image") {
		return
	}
	w.flushUploads(ctx, w.frames, "frames", "growth frames", "growth frames")
}

// flushUploads is flushPreviews for one store: kind is the outbox kind and
// the path's last segment. False when the server asked to wait (429).
func (w *Watcher) flushUploads(ctx context.Context, f *previewFetcher, kind, what, label string) bool {
	ready := f.ready(w.deps.Now())
	if len(ready) == 0 {
		return true
	}
	waiting := map[string]bool{}
	for _, e := range w.pending {
		waiting[e.TaskID] = true
	}
	server, token := w.settings()
	saveTo := server
	if saveTo == "" {
		saveTo = w.lastServer
	}
	now := w.deps.Now()
	saved := false
	defer func() {
		if saved && w.deps.Wake != nil {
			w.deps.Wake()
		}
	}()
	id := w.printer.PrinterID
	for _, r := range ready {
		if waiting[r.key] {
			continue
		}
		path := "/v1/printers/" + id + "/jobs/" + api.QuoteSegment(r.key) + "/" + kind
		if saveTo != "" {
			_, err := w.deps.Store.Put(kind, id+"/"+r.key, http.MethodPut, path, r.body, saveTo,
				label+" of job "+r.key, id+"/"+r.key)
			if err == nil {
				f.sent(r.key)
				saved = true
				continue
			}
		}
		if server == "" || token == "" {
			f.later(r.key, retryDelay, now)
			logx.Infof("%s: %s of job %s not delivered (no server or token to send it with); retrying", w.printer.Serial, what, r.key)
			continue
		}
		_, answer, err := w.deps.Client.Do(ctx, http.MethodPut, server, path, r.body, token)
		var he *api.HTTPError
		switch {
		case err == nil:
			f.sent(r.key)
			if pb, ok := r.body.(*PreviewBody); ok && pb.DataB64 != "" {
				if kept, ok := answer["saved"].(bool); ok && !kept {
					logx.Infof("%s: job %s: the print keeps the preview it had", w.printer.Serial, r.key)
				}
			}
		case errors.As(err, &he) && he.Status == http.StatusTooManyRequests:
			f.later(r.key, retryAfter(he), now)
			return false
		case errors.As(err, &he) && (he.Status >= 500 || he.Status == http.StatusUnauthorized || he.Status == http.StatusNotFound):
			f.later(r.key, retryDelay, now)
		case errors.As(err, &he):
			logx.Warnf("%s: the server refused the %s of job %s (%d)", w.printer.Serial, what, r.key, he.Status)
			f.drop(r.key)
		default:
			f.later(r.key, retryDelay, now)
			logx.Infof("%s: %s of job %s not delivered (%v); retrying", w.printer.Serial, what, r.key, err)
		}
	}
	return true
}
