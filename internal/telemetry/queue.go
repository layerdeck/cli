package telemetry

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
)

// The client's caps on crash reports: at most PerDay in any 24 hours, and
// one signature at most once per SameEvery. A report over a cap is
// dropped when it is made, so a crash loop never fills the queue.
const (
	PerDay    = 20
	SameEvery = time.Hour
	day       = 24 * time.Hour
	lockWait  = 2 * time.Second
)

// QueueName is the crash queue's file in the state folder.
const QueueName = "crashes.json"

// Queue is the crash reports waiting to be sent, and what the caps count,
// in one file of the state folder. The hook and the daemon both write it,
// under its lock; only the daemon sends.
type Queue struct{ Path string }

type queueFile struct {
	Pending []Crash `json:"pending"`
	// Made is when each report of the last 24 hours was made, with its
	// signature, sent or not: the caps count these.
	Made []made `json:"made"`
}

type made struct {
	Signature string `json:"signature"`
	At        string `json:"at"`
}

var (
	pathMu    sync.Mutex
	queuePath = func() string { return filepath.Join(state.Dir(), QueueName) }
)

// DefaultQueue is the queue in the state folder.
func DefaultQueue() Queue {
	pathMu.Lock()
	defer pathMu.Unlock()
	return Queue{Path: queuePath()}
}

// SetQueuePath points DefaultQueue at path until the returned function
// runs; for tests.
func SetQueuePath(path string) (restore func()) {
	pathMu.Lock()
	old := queuePath
	queuePath = func() string { return path }
	pathMu.Unlock()
	return func() {
		pathMu.Lock()
		queuePath = old
		pathMu.Unlock()
	}
}

var recorded = make(chan struct{}, 1)

// Recorded is signalled after a report is queued in this process, so the
// daemon sends it at once.
func Recorded() <-chan struct{} { return recorded }

func (q Queue) read() queueFile {
	var f queueFile
	raw, err := os.ReadFile(q.Path)
	if err == nil {
		_ = json.Unmarshal(raw, &f) // a file that does not parse starts again empty
	}
	return f
}

// change runs fn on the queue under its lock and writes what fn left.
func (q Queue) change(fn func(f *queueFile) bool) error {
	lock, err := fsx.TryLock(q.Path+".lock", lockWait)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	f := q.read()
	if !fn(&f) {
		return nil
	}
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(q.Path, raw)
}

// Record queues c, made at now, unless a cap says no: PerDay reports in
// the last 24 hours, or one with the same signature in the last hour. It
// reports whether c was queued.
func (q Queue) Record(c Crash, now time.Time) (bool, error) {
	sig := Signature(c)
	queued := false
	err := q.change(func(f *queueFile) bool {
		kept := f.Made[:0]
		for _, m := range f.Made {
			if at, err := time.Parse(time.RFC3339, m.At); err == nil && now.Sub(at) < day {
				kept = append(kept, m)
			}
		}
		f.Made = kept
		if len(f.Made) >= PerDay {
			return true
		}
		for _, m := range f.Made {
			at, _ := time.Parse(time.RFC3339, m.At)
			if m.Signature == sig && now.Sub(at) < SameEvery {
				return true
			}
		}
		f.Made = append(f.Made, made{Signature: sig, At: now.UTC().Format(time.RFC3339)})
		f.Pending = append(f.Pending, c)
		if len(f.Pending) > PerDay {
			f.Pending = f.Pending[len(f.Pending)-PerDay:]
		}
		queued = true
		return true
	})
	if queued && err == nil {
		select {
		case recorded <- struct{}{}:
		default:
		}
	}
	return queued && err == nil, err
}

// Pending is the reports waiting, oldest first.
func (q Queue) Pending() []Crash { return q.read().Pending }

// Drop takes the reports in sent (by signature and time) out of the
// queue: sent, or refused for good.
func (q Queue) Drop(sent []Crash) error {
	if len(sent) == 0 {
		return nil
	}
	gone := map[[2]string]bool{}
	for _, c := range sent {
		gone[[2]string{Signature(c), c.OccurredAt}] = true
	}
	return q.change(func(f *queueFile) bool {
		kept := f.Pending[:0]
		for _, c := range f.Pending {
			if !gone[[2]string{Signature(c), c.OccurredAt}] {
				kept = append(kept, c)
			}
		}
		f.Pending = kept
		return true
	})
}

// Clear drops every waiting report: crash reports were turned off. The
// caps' count stays.
func (q Queue) Clear() error {
	if _, err := os.Stat(q.Path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if len(q.Pending()) == 0 {
		return nil
	}
	return q.change(func(f *queueFile) bool { f.Pending = nil; return true })
}
