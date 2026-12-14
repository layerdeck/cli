package ams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/version"
	"github.com/layerdeck/cli/internal/watcher"
)

const (
	// captureSeconds is how long a capture records after the full report,
	// unless --capture-seconds says.
	captureSeconds = 60
	// maxCaptureSeconds is long enough to walk to the printer and load a
	// spool.
	maxCaptureSeconds = 1800
	// replayStart is when a replayed capture begins (Python's start).
	replayStart = 1_700_000_000
)

// capture records the printer's full report and seconds of changes after
// it, redacts the recording and writes it to --capture (Python's
// capture_to and record). Nothing is written when it is interrupted or the
// connection drops.
func (r *runner) capture(ctx context.Context, entry config.Printer, seconds time.Duration) error {
	path := r.o.capture
	r.say("recording printer %s for %d s after its full report…", entry.Serial, int(seconds/time.Second))
	code, err := r.accessCode(entry)
	if err != nil {
		return err
	}
	conn, err := r.connect(ctx, entry)
	if err != nil {
		return err
	}
	defer conn.Close()
	started := r.env.Now()
	var reports []bambu.TimedReport
	// The recording ends seconds after the full report, or after the
	// connect timeout without one.
	wait := time.NewTimer(conn.ReportWait())
	defer wait.Stop()
	var end *time.Timer
	var ended <-chan time.Time
	startEnd := func() {
		if end == nil {
			end = time.NewTimer(seconds)
			ended = end.C
		}
	}
	defer func() {
		if end != nil {
			end.Stop()
		}
	}()
record:
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-conn.Lost():
			return fmt.Errorf("%w, so nothing was written", err)
		case <-wait.C:
			startEnd()
		case <-ended:
			break record
		case m := <-conn.Messages():
			reports = append(reports, bambu.TimedReport{After: max(m.At.Sub(started), 0), Raw: m.Raw, Msg: m.Msg})
			if bambu.IsFullReport(m.Msg) {
				startEnd()
			}
		}
	}
	conn.Close()
	doc := bambu.NewCapture("layerdeck "+version.Version, seconds, r.env.Now(), reports)
	x := bambu.Redaction{Serial: entry.Serial, IPs: []string{entry.IP}, AccessCode: code, AccessCodes: r.knownCodes(entry)}
	if err := bambu.WriteCapture(path, doc, x); err != nil {
		return fmt.Errorf("cannot write the capture: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	r.say("wrote %s", abs)
	if doc.Pushall == nil {
		r.say("the printer sent no full AMS report. The file holds only what it did send")
	}
	r.say("The serial, IP addresses, access code, RFID tag ids and job names are replaced by placeholders. " +
		"Please share this file with the Layerdeck maintainers (an issue or an email): it replaces the " +
		"hand-built fixture script/testdata/ams2pro_pushall.json with a real report.")
	return nil
}

// knownCodes is every access code this run may know for the printer, used
// or not: the entry's access_code, the content of its access_code_file,
// and $LAYERDECK_ACCESS_CODE. A capture redacts each.
func (r *runner) knownCodes(entry config.Printer) []string {
	codes := []string{entry.AccessCode, strings.TrimSpace(r.env.Getenv("LAYERDECK_ACCESS_CODE"))}
	if entry.AccessCodeFile != "" {
		if code, err := (config.Printer{AccessCodeFile: entry.AccessCodeFile}).AccessCodeValue(); err == nil {
			codes = append(codes, code)
		}
	}
	return codes
}

// replayLoads prints the filament loads the watcher would report from a
// capture, one JSON object a line, and sends nothing (Python's
// replay_loads_main).
func (r *runner) replayLoads() int {
	path := r.o.replayLoads
	data, err := os.ReadFile(path)
	var doc map[string]any
	if err == nil {
		err = json.Unmarshal(data, &doc)
	}
	if err != nil {
		var se *json.SyntaxError
		if errors.As(err, &se) {
			err = fmt.Errorf("not JSON (%w)", err)
		}
		r.say("%s: %v", path, err)
		return 1
	}
	if !bambu.IsCapture(doc) {
		r.say("%s is not a --capture file", path)
		return 1
	}
	loads := replay(doc)
	for _, body := range loads {
		line, err := sortedJSON(body)
		if err != nil {
			r.say("%s: %v", path, err)
			return 1
		}
		fmt.Fprintf(r.env.Stdout, "%s\n", line)
	}
	r.say("%d filament load(s) outside a print", len(loads))
	return 0
}

// replay is the loads a capture holds, through the driver's load detector
// and the watcher's settle time, with the capture's own timings.
func replay(doc map[string]any) []watcher.LoadBody {
	state, detector := bambu.NewState(), bambu.NewLoadDetector()
	var loads watcher.LoadReplay
	start := time.Unix(replayStart, 0).UTC()
	for _, m := range bambu.CaptureMessages(doc) {
		at := start.Add(m.After)
		state.Apply(m.Msg)
		detector.Observe(m.Msg, state, at)
		loads.Observe(detector.Report(state), at)
	}
	return loads.End()
}

// sortedJSON is v with its keys sorted, as Python's json.dumps(...,
// sort_keys=True) orders them.
func sortedJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, err
	}
	return json.Marshal(generic)
}
