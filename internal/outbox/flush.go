package outbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
)

// FlushOptions: the config's server and token at the time of the flush,
// how long to wait for another flusher, and the hook's budget.
type FlushOptions struct {
	Server, Token string
	// Wait is how long to wait for another flusher; never past Deadline.
	Wait time.Duration
	// Deadline, when set, is the wall-clock end of the whole flush: the
	// lock wait, every send and Must's send end by then. Older items stop
	// mustShare before it, so Must (a file's base name) still gets a try.
	Deadline time.Time
	Must     string
}

// mustShare is the end of the budget kept for Must.
var mustShare = 3 * time.Second

// maxRetryAfter is the longest wait a 429 can ask for: the ceiling of the
// backoff.
const maxRetryAfter = 1800 * time.Second

// maxField bounds each string kept of a server's answer, in characters.
const maxField = 300

// Sent is one item's answer.
type Sent struct {
	Item     *Item
	Status   int
	Response map[string]any
	file     string
}

// FlushResult is what one flush did.
type FlushResult struct {
	Sent, Rejected []Sent
	// Waiting is what the flush left in the queue for this server: an item
	// kept, one sent or refused whose file could not be removed or moved,
	// a newer copy saved during a send, and every item not read before the
	// deadline (whatever its server).
	Waiting     int
	OtherServer int    // items kept for a server this computer is not linked to now
	Stopped     string // why the flush stopped early
	RetryAfter  time.Duration
	Locked      bool // another process was flushing
	// TokenRejected: the server answered 401, so it refused the token
	// itself (a revoked link). A 403 stops the flush too, but may refuse
	// only that item's printer, so it does not count.
	TokenRejected bool
}

// Outcome is sent, rejected or waiting, for one item's file.
func (r FlushResult) Outcome(file string) string {
	name := filepath.Base(file)
	for _, s := range r.Sent {
		if s.file == name {
			return "sent"
		}
	}
	for _, s := range r.Rejected {
		if s.file == name {
			return "rejected"
		}
	}
	return "waiting"
}

// Response is the status and answer for one item's file.
func (r FlushResult) Response(file string) (int, map[string]any) {
	name := filepath.Base(file)
	for _, s := range append(append([]Sent{}, r.Sent...), r.Rejected...) {
		if s.file == name {
			return s.Status, s.Response
		}
	}
	return 0, nil
}

var (
	saidMu sync.Mutex
	said   = map[string]bool{}
)

// sayOnce logs a warning once per process.
func sayOnce(message string) {
	saidMu.Lock()
	defer saidMu.Unlock()
	if !said[message] {
		said[message] = true
		logx.Warnf("%s", message)
	}
}

func resetSaid() {
	saidMu.Lock()
	said = map[string]bool{}
	saidMu.Unlock()
}

func short(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err // without the URL
	}
	text := err.Error()
	if len(text) > 300 {
		text = text[:300]
	}
	return text
}

// safeFields are the only parts of a server's refusal that are kept, at
// the top and inside "error": what a person needs to see why the server
// said no. The answer may echo anything else, credentials included.
var safeFields = []string{"code", "message", "detail", "field", "status"}

// safeAnswer is what is kept of a server's answer in rejected/ and in the
// log: the safe fields only, each a number, a boolean or a string of at
// most maxField characters with the token REDACTED.
func safeAnswer(resp map[string]any, token string) map[string]any {
	out := pickSafe(resp, token)
	if inner, ok := resp["error"].(map[string]any); ok {
		if kept := pickSafe(inner, token); len(kept) > 0 {
			out["error"] = kept
		}
	}
	return out
}

func pickSafe(m map[string]any, token string) map[string]any {
	out := map[string]any{}
	for _, k := range safeFields {
		switch v := m[k].(type) {
		case string:
			if token != "" {
				v = strings.ReplaceAll(v, token, "REDACTED")
			}
			if r := []rune(v); len(r) > maxField {
				v = string(r[:maxField]) + "…"
			}
			out[k] = v
		case float64, bool:
			out[k] = v
		}
	}
	return out
}

// parseRetryAfter is how long a 429 asks to wait: its Retry-After in seconds,
// 60 when that is missing, not a number, not finite or negative, and never
// more than maxRetryAfter (so the Duration cannot overflow).
func parseRetryAfter(header string) time.Duration {
	wait := 60.0
	if v, err := strconv.ParseFloat(header, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 {
		wait = min(v, maxRetryAfter.Seconds())
	}
	return time.Duration(wait * float64(time.Second))
}

// deliver is _deliver: one try. outcome is sent, rejected (permanent),
// retry (keep this one, go on), server (a server error) or stop (nothing
// more will go through now).
func (s *Store) deliver(ctx context.Context, item *Item, server, token string, timeout time.Duration) (outcome string, status int, resp map[string]any, errText string, retryAfter time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status, resp, err := s.Client.Do(ctx, item.Method, server, item.Path, item.Body, token)
	if err == nil {
		return "sent", status, resp, "", 0
	}
	var he *api.HTTPError
	var insecure *api.InsecureServerError
	var invalid *api.InvalidServerError
	var badPath *api.InvalidPathError
	switch {
	case errors.As(err, &badPath):
		// Refused before anything was dialled; it can never be sent.
		return "rejected", 0, map[string]any{}, err.Error(), 0
	case errors.As(err, &he):
		status, resp = he.Status, he.Body
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			sayOnce(hint.RejectedToken() + "; saved items wait until then")
			return "stop", status, resp, fmt.Sprintf("the token was refused (%d)", status), 0
		case status == http.StatusTooManyRequests:
			return "stop", status, resp, "the server asked to wait (429)", parseRetryAfter(he.Header.Get("Retry-After"))
		case status == http.StatusRequestTimeout || status >= 500:
			return "server", status, resp, fmt.Sprintf("the server answered %d", status), 0
		case status == http.StatusNotFound && item.Kind == "preview":
			return "retry", status, resp, "the print for this job is not recorded yet (404)", 0
		}
		return "rejected", status, resp, fmt.Sprintf("refused (%d)", status), 0
	case errors.As(err, &insecure), errors.As(err, &invalid):
		return "stop", 0, map[string]any{}, err.Error(), 0
	}
	return "stop", 0, map[string]any{}, "could not reach the server: " + short(err), 0
}

var (
	// errReplaced: a Put saved a newer copy while this one was being sent.
	errReplaced = errors.New("a newer copy was saved meanwhile")
	// errCleared: the file was gone (cleared, or settled by another flush).
	errCleared = errors.New("the item was cleared meanwhile")
)

// settle makes change to path only if path still holds raw, the bytes this
// flush read before it sent them, under the write lock. A Put that
// replaced the item meanwhile wins (errReplaced), and the new copy waits
// for the next flush; a file that is gone is errCleared. Any other error
// (the lock, or change itself) means the item is still where it was. The
// wait for the write lock ends at deadline (the flush's Deadline; zero is
// none), so a writer that holds .put.lock cannot push the hook past its
// budget.
func (s *Store) settle(path string, raw []byte, deadline time.Time, change func() error) error {
	lock, err := s.lockQueue(deadline)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	now, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return errCleared
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(now, raw) {
		return errReplaced
	}
	return change()
}

// left reports whether an item stays in the queue after settle: anything
// but a change that was made or a file that is gone.
func left(err error) bool { return err != nil && !errors.Is(err, errCleared) }

// stays reports whether an item is still queued after settle moved it (or
// tried to), and says why when the move failed: what names the item and
// the refusal, err is the cause (the lock, the copy to rejected/, or the
// removal of the original). A newer copy saved meanwhile (errReplaced) is
// no failure: it just waits. Never pass the body or the token in what.
func stays(err error, what, folder string) bool {
	if !left(err) {
		return false
	}
	if !errors.Is(err, errReplaced) {
		logx.Warnf("%s, but it stays in the outbox: %v; make %s writable and not a link, and it is moved on the next flush", what, err, folder)
	}
	return true
}

// remove is a change for settle: the item file goes.
func remove(path string) func() error {
	return func() error {
		if err := removeFile(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
}

// dropStaleTemps removes a temp file a crash left behind mid-write, after
// an hour.
func (s *Store) dropStaleTemps() {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".tmp") {
			if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > time.Hour {
				_ = os.Remove(filepath.Join(s.Dir, e.Name()))
			}
		}
	}
}

// reject moves a refused item to rejected/ with the answer (already made
// safe), and keeps the newest MaxRejected there. item is nil for a file
// that is not an item. The caller holds the write lock. An error means the
// item is still in the queue: it was not copied to rejected/, or not
// removed after the copy.
func (s *Store) reject(path string, item *Item, status int, resp map[string]any) error {
	folder := filepath.Join(s.Dir, "rejected")
	if resp == nil {
		resp = map[string]any{}
	}
	rej := &Rejection{Status: status, Response: resp, At: nowUTC()}
	var data []byte
	var err error
	if item == nil {
		data, err = encode(map[string]any{"unreadable": filepath.Base(path), "rejected": rej})
	} else {
		copied := *item
		copied.Rejected = rej
		data, err = encodeItem(copied)
	}
	if err == nil {
		err = writeFile(filepath.Join(folder, filepath.Base(path)), data)
	}
	if err == nil {
		err = remove(path)()
	}
	if err != nil {
		return fmt.Errorf("cannot move %s to %s: %w", filepath.Base(path), folder, err)
	}
	if item != nil {
		s.noteNotSent([]string{filepath.Base(path)}, NotSentRefused)
	}
	kept := listJSON(folder)
	if extra := len(kept) - s.MaxRejected; extra > 0 {
		sort.Strings(kept)
		for _, old := range kept[:extra] {
			_ = removeFile(old)
		}
	}
	return nil
}

func parseStamp(s string) time.Time {
	t, err := time.Parse("2006-01-02T15:04:05Z", s)
	if err != nil {
		return time.Now() // unreadable counts as new, as Python's _epoch
	}
	return t
}

func itemName(item *Item, file string) string {
	if item.Label != "" {
		return item.Label
	}
	return file
}

// Flush is flush_outbox: send the waiting items in creation order. It
// stops at the first sign that nothing more will go through; a refusal is
// permanent and moves the item to rejected/. Items for another server stay
// and are not sent. o.Server is parsed once: an address that does not
// parse sends nothing, and each item goes only to its own server, by the
// canonical form (api.SameServer), with a path api.CheckPath accepts.
func (s *Store) Flush(ctx context.Context, o FlushOptions) FlushResult {
	var r FlushResult
	s.dropStaleTemps()
	if len(s.Files()) == 0 {
		return r
	}
	to, err := api.ParseServer(o.Server)
	if err != nil {
		r.Stopped = "the server address cannot be used: " + short(err)
		r.Waiting = s.Count()
		return r
	}
	budgeted := !o.Deadline.IsZero()
	wait := o.Wait
	if budgeted {
		wait = max(0, min(wait, time.Until(o.Deadline)))
	}
	lock, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), wait)
	if err != nil {
		r.Waiting = s.Count()
		if errors.Is(err, fsx.ErrBusy) {
			r.Locked = true
			r.Stopped = "another Layerdeck process is sending saved items"
			return r
		}
		r.Stopped = fmt.Sprintf("cannot use the outbox %s (%v); make it a folder of yours that is not a link; the saved items stay", s.Dir, short(err))
		logx.Warnf("%s", r.Stopped)
		return r
	}
	defer func() { _ = lock.Unlock() }()

	server := to.String()
	failures, old := 0, 0
	held := map[string]bool{}
	others := map[string]bool{}
	cutoff := time.Now().Add(-OldDays * 24 * time.Hour)
	rejected := filepath.Join(s.Dir, "rejected")
	for _, path := range s.Files() {
		name := filepath.Base(path)
		// end is when this item's send must be over: the deadline, or for an
		// older item mustShare before it. Past it the file is not even read,
		// so a long queue costs nothing once the budget is spent; it counts
		// as waiting, whatever its server.
		end := o.Deadline
		if budgeted && o.Must != "" && name != o.Must {
			end = end.Add(-mustShare)
		}
		if budgeted && !time.Now().Before(end) {
			r.Waiting++
			continue
		}
		// Read under the write lock: never an item whose folder sync failed
		// and that Put is taking back.
		raw, err := s.readPublished(path, o.Deadline)
		if errors.Is(err, os.ErrNotExist) {
			continue // cleared meanwhile
		}
		if err != nil {
			logx.Warnf("cannot read saved item %s (%v); it stays", name, err)
			r.Waiting++
			continue
		}
		item, err := decodeItem(raw, name)
		if err != nil {
			switch moved := s.settle(path, raw, o.Deadline, func() error { return s.reject(path, nil, 0, nil) }); {
			case moved == nil:
				logx.Warnf("%s is not an outbox item; moved to %s", name, rejected)
			case stays(moved, name+" is not an outbox item", rejected):
				r.Waiting++
			}
			continue
		}
		if !api.SameServer(item.Server, server) {
			r.OtherServer++
			others[api.Shown(item.Server)] = true
			continue
		}
		// A path that could leave the server is never sent: an imported or
		// edited item could otherwise take the bearer elsewhere.
		if err := api.CheckPath(item.Path); err != nil {
			r.Rejected = append(r.Rejected, Sent{item, 0, map[string]any{}, name})
			moved := s.settle(path, raw, o.Deadline, func() error { return s.reject(path, item, 0, map[string]any{}) })
			if moved == nil {
				logx.Warnf("saved %s %s was not sent (%v); moved to %s; delete it with: %s", item.Kind, itemName(item, name), err,
					rejected, hint.Command("outbox", "clear", "--rejected"))
			} else if stays(moved, fmt.Sprintf("saved %s %s was not sent (%v)", item.Kind, itemName(item, name), err), rejected) {
				r.Waiting++
			}
			continue
		}
		if r.Stopped != "" || (item.Group != "" && held[item.Group]) {
			r.Waiting++
			if item.Group != "" {
				held[item.Group] = true
			}
			continue
		}
		if parseStamp(item.CreatedAt).Before(cutoff) {
			old++
		}
		if o.Token == "" {
			r.Stopped = "this computer is not linked"
			r.Waiting++
			continue
		}
		timeout := api.Timeout
		if budgeted {
			timeout = min(timeout, time.Until(end))
		}
		outcome, status, resp, errText, retryAfter := s.deliver(ctx, item, server, o.Token, timeout)
		switch outcome {
		case "sent":
			// The server has it. Whether the file goes is another matter: an
			// item that stays is counted as waiting and sent again, which the
			// server records once.
			failures = 0
			r.Sent = append(r.Sent, Sent{item, status, resp, name})
			switch err := s.settle(path, raw, o.Deadline, remove(path)); {
			case errors.Is(err, errReplaced):
				logx.Infof("saved %s %s changed while it was being sent; the new copy waits", item.Kind, itemName(item, name))
				r.Waiting++
			case left(err):
				logx.Warnf("the server has saved %s %s, but %s could not be removed (%v); it is sent again next time, and the server records it once",
					item.Kind, itemName(item, name), path, err)
				r.Waiting++
			}
			continue
		case "rejected":
			failures = 0
			safe := safeAnswer(resp, o.Token)
			body, _ := encode(safe)
			r.Rejected = append(r.Rejected, Sent{item, status, resp, name})
			switch err := s.settle(path, raw, o.Deadline, func() error { return s.reject(path, item, status, safe) }); {
			case err == nil:
				logx.Warnf("the server refused saved %s %s (%d %.300s); moved to %s", item.Kind, itemName(item, name), status, body, rejected)
			case stays(err, fmt.Sprintf("the server refused saved %s %s (%d %.300s)", item.Kind, itemName(item, name), status, body), rejected):
				r.Waiting++
			}
			continue
		}
		// Kept: note the attempt, keep its group in order.
		item.Attempts++
		item.LastError = errText
		item.LastAttemptAt = nowUTC()
		if outcome == "retry" && item.Kind == "preview" && item.Attempts >= PreviewTries {
			safe := safeAnswer(resp, o.Token)
			r.Rejected = append(r.Rejected, Sent{item, status, resp, name})
			moved := s.settle(path, raw, o.Deadline, func() error { return s.reject(path, item, status, safe) })
			if moved == nil {
				logx.Warnf("saved plate image %s still has no print after %d tries; moved to %s", item.Label, item.Attempts, rejected)
			} else if stays(moved, fmt.Sprintf("saved plate image %s still has no print after %d tries", item.Label, item.Attempts), rejected) {
				r.Waiting++
			}
			continue
		}
		data, err := encodeItem(*item)
		if err == nil {
			err = s.settle(path, raw, o.Deadline, func() error { return writeFile(path, data) })
		}
		switch {
		case err == nil, errors.Is(err, errReplaced):
		case errors.Is(err, errCleared):
			// The file is gone: nothing of this item is queued any more.
		default:
			logx.Warnf("could not note the attempt on saved %s %s (%v); it stays as it was", item.Kind, itemName(item, name), err)
		}
		if !errors.Is(err, errCleared) {
			r.Waiting++
		}
		if item.Group != "" {
			held[item.Group] = true
		}
		// A send the budget cut short is not a sign that nothing goes
		// through: the item waits, and Must still gets its try.
		cut := budgeted && outcome == "stop" && status == 0 && !time.Now().Before(end)
		switch {
		case cut:
		case outcome == "server":
			failures++
			if failures >= 2 {
				r.Stopped = "the server is failing (" + errText + ")"
			}
		case outcome == "stop":
			r.Stopped, r.RetryAfter = errText, retryAfter
			r.TokenRejected = status == http.StatusUnauthorized
		}
	}
	if old > 0 {
		sayOnce(fmt.Sprintf("%d saved items are older than %d days; they are still sent, with their own times", old, OldDays))
	}
	if len(others) > 0 {
		names := make([]string, 0, len(others))
		for o := range others {
			names = append(names, o)
		}
		sort.Strings(names)
		sayOnce(fmt.Sprintf("%d saved items are for %s, not %s that this computer is linked to now; they stay saved and go only "+
			"to their own server. Drop them with: %s", r.OtherServer, strings.Join(names, ", "), server, hint.Command("outbox", "clear", "--other-servers")))
	}
	backlog := 0
	for _, sent := range r.Sent {
		if sent.file != o.Must {
			backlog++
		}
	}
	if backlog > 0 {
		plural := "s"
		if backlog == 1 {
			plural = ""
		}
		logx.Infof("sent %d saved item%s", backlog, plural)
	}
	return r
}
