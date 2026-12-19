// Package outbox keeps what could not be sent yet: a print, a print event,
// a filament load or a plate image. Each is saved before the first send and
// sent later in the order it was made. It is the outbox of
// layerdeck_print.py 1.6.12, file for file, so the two can be copied into
// each other.
//
// Never queued: the AMS tray report (the next one supersedes it) and live
// progress (stale by the time it could be resent). Delivery is idempotent
// on the server, so a resend after a crash between "sent" and "removed"
// records nothing twice.
package outbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/state"
)

const (
	Format       = "layerdeck-outbox"
	MaxItems     = 500
	MaxBytes     = 50 << 20
	MaxPreview   = 1 << 20 // a plate image bigger than this is not kept
	MaxRejected  = 100
	OldDays      = 30 // older items are still sent, with a warning
	PreviewTries = 10 // a preview answered 404 (its print not recorded yet) is retried this often
	HookBudget   = 10 * time.Second
	// PutWait bounds how long Put waits for another writer of the folder.
	// The write lock is held for milliseconds, so this only runs out when
	// something is badly stuck.
	PutWait = 2 * time.Second
	// ImportWait bounds how long ImportPython (Task 21) waits for Python's
	// own outbox lock, held by a Python flush.
	ImportWait = 5 * time.Second
)

// putLockName is the folder's write lock: every change to the queue holds
// it (Put, a flush settling an item, the Python import, clear), and so
// does a server switch (state.LockQueue). A flush holds ".lock" for its
// whole run as well; Put never waits for that one.
const putLockName = state.QueueLockName

// ErrNotKept: a plate image over MaxPreview is not saved.
var ErrNotKept = errors.New("a plate image over the outbox's size cap is not kept")

// Rejection is the server's refusal, kept with an item in rejected/.
type Rejection struct {
	Status   int            `json:"status"`
	Response map[string]any `json:"response"`
	At       string         `json:"at"`
}

// Item is one saved request, field for field as Python writes it.
type Item struct {
	Format        string          `json:"format"`
	Kind          string          `json:"kind"`
	Key           string          `json:"key"`
	Group         string          `json:"group"`
	Label         string          `json:"label"`
	Method        string          `json:"method"`
	Path          string          `json:"path"`
	Server        string          `json:"server"`
	CreatedAt     string          `json:"created_at"`
	Attempts      int             `json:"attempts"`
	LastError     string          `json:"last_error"`
	Body          json.RawMessage `json:"body"`
	LastAttemptAt string          `json:"last_attempt_at,omitempty"`
	Rejected      *Rejection      `json:"rejected,omitempty"`
}

// Store is one outbox folder.
type Store struct {
	Dir string
	// Root is the state folder Dir sits in ("" for none): every change
	// checks each folder from Root down to Dir first.
	Root        string
	Client      *api.Client
	MaxItems    int
	MaxBytes    int
	MaxPreview  int
	MaxRejected int
	PutWait     time.Duration
	ImportWait  time.Duration

	mu  sync.Mutex
	seq int64
}

// New is a store with Python's limits.
func New(dir string, client *api.Client) *Store {
	return &Store{Dir: dir, Client: client, MaxItems: MaxItems, MaxBytes: MaxBytes, MaxPreview: MaxPreview,
		MaxRejected: MaxRejected, PutWait: PutWait, ImportWait: ImportWait}
}

func keyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:16]
}

func nowUTC() string { return time.Now().UTC().Format("2006-01-02T15:04:05Z") }

// encode is compact JSON without HTML escaping, for Go values, and ASCII
// only like Python's json.dumps (ensure_ascii): Python reads an item with
// the locale's encoding, so a raw UTF-8 byte could make it unreadable
// there. An item is written with encodeItem, which keeps its body's bytes
// as they are.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return asciiOnly(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// asciiOnly writes every rune above "}" (0x7e) as \uXXXX (lowercase
// hex, a surrogate pair above the BMP), as Python's json.dumps does; that
// includes DEL (0x7f). In valid JSON such a rune can only sit inside a
// string, so a rune-by-rune pass is safe.
func asciiOnly(b []byte) []byte {
	const hexDigits = "0123456789abcdef"
	var out []byte
	put := func(u rune) {
		out = append(out, '\\', 'u', hexDigits[u>>12&0xf], hexDigits[u>>8&0xf], hexDigits[u>>4&0xf], hexDigits[u&0xf])
	}
	for i, r := range string(b) {
		switch {
		case r < 0x7f: // plain ASCII; encoding/json already escaped the control characters
			if out != nil {
				out = append(out, byte(r))
			}
			continue
		case out == nil:
			out = append(make([]byte, 0, len(b)+16), b[:i]...)
		}
		if r > 0xffff {
			r -= 0x10000
			put(0xd800 + r>>10)
			put(0xdc00 + r&0x3ff)
		} else {
			put(r)
		}
	}
	if out == nil {
		return b
	}
	return out
}

func firstRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

func listJSON(dir string) []string {
	entries, err := os.ReadDir(dir) // sorted by name: creation order
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out
}

// Files are the waiting items, oldest first.
func (s *Store) Files() []string { return listJSON(s.Dir) }

// RejectedFiles are the refused items kept for a person to look at.
func (s *Store) RejectedFiles() []string { return listJSON(filepath.Join(s.Dir, "rejected")) }

// Count is how many items wait.
func (s *Store) Count() int { return len(s.Files()) }

// ReadItem reads one item; an error when it is not an outbox item. Its
// body is kept byte for byte (decodeItem).
func ReadItem(path string) (*Item, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return decodeItem(raw, filepath.Base(path))
}

// Test seams: how an item file is written and removed.
var (
	writeFile  = fsx.WriteAtomic
	removeFile = os.Remove
)

// publish writes an item file; the caller holds the write lock. Every
// reader that may send an item takes that lock too (readPublished), so it
// never sees a file whose folder sync failed: before it lets go, publish
// takes such a file back, restoring old (the copy it replaced, which was
// durable) or removing a new one, and returns the error. Only a durable
// item can be sent.
func (s *Store) publish(path string, data, old []byte) error {
	err := writeFile(path, data)
	if !errors.Is(err, fsx.ErrNotDurable) {
		return err
	}
	var undo error
	if old != nil {
		// The old copy was durable; if this sync fails too, it is still
		// the one in place.
		if undo = writeFile(path, old); errors.Is(undo, fsx.ErrNotDurable) {
			undo = nil
		}
	} else if undo = removeFile(path); errors.Is(undo, os.ErrNotExist) {
		undo = nil
	}
	if undo != nil {
		logx.Warnf("could not take back %s after its folder could not be synced (%v); it may be sent before it is safe on disk", filepath.Base(path), undo)
	}
	return err
}

// readPublished reads an item file under the write lock, waiting for it
// no later than deadline (zero is none): never a file publish is still
// writing or taking back.
func (s *Store) readPublished(path string, deadline time.Time) ([]byte, error) {
	lock, err := s.lockQueue(deadline)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()
	return os.ReadFile(path)
}

// ensureDir makes the outbox folder private, and with Root set checks
// every folder from the state root down to it (fsx.PrivateTree): a
// symlink at the root or at the outbox is refused, never written through.
func (s *Store) ensureDir() error {
	if s.Root != "" {
		return fsx.PrivateTree(s.Root, s.Dir)
	}
	return fsx.PrivateDir(s.Dir)
}

// lockQueue checks the folders (ensureDir), then takes the folder's write
// lock, waiting at most PutWait, and, when deadline is set (not zero),
// never past it: a deadline already gone leaves one try. A zero deadline
// is no deadline, as in FlushOptions.
func (s *Store) lockQueue(deadline time.Time) (*fsx.Lock, error) {
	if err := s.ensureDir(); err != nil {
		return nil, err
	}
	wait := s.PutWait
	if !deadline.IsZero() {
		wait = max(0, min(wait, time.Until(deadline)))
	}
	lock, err := fsx.TryLock(filepath.Join(s.Dir, putLockName), wait)
	if err != nil {
		return nil, fmt.Errorf("the outbox %s is busy: %w", s.Dir, err)
	}
	return lock, nil
}

// Put saves a request to send later and returns its file. A second item
// with the same kind, key and server replaces the first in place; one for
// another server is never touched: the file name is Python's (kind and
// key), so Put reads the server of each item with that name. group keeps
// items in order: once one of a group waits, the later ones wait too. The
// lookup and the write happen under the folder's write lock, so two
// processes saving one print leave one item. The server is stored in its
// canonical form; an address that does not parse (one with a user name or
// password included) and a path that could leave the server are refused
// before anything is written. A json.RawMessage body is kept byte for
// byte, Python's NaN included; one that is not JSON as Python reads it is
// refused. The item is published only when its folder sync succeeds
// (publish).
func (s *Store) Put(kind, key, method, path string, body any, server, label, group string) (string, error) {
	what := label
	if what == "" {
		what = kind
	}
	to, err := api.ParseServer(server)
	if err == nil {
		err = api.CheckPath(path)
	}
	if err != nil {
		logx.Warnf("not saving %s to send later: %v", what, err)
		return "", err
	}
	var rawBody []byte
	if raw, ok := body.(json.RawMessage); ok {
		if !pyValid(raw) {
			err := fmt.Errorf("the body of %s: %w", what, errNotJSON)
			logx.Warnf("not saving %s to send later: %v", what, err)
			return "", err
		}
		rawBody = raw // as the caller made it: never re-spelled
	} else if rawBody, err = encode(body); err != nil {
		return "", err
	}
	item := Item{
		Format: Format, Kind: kind, Key: key, Group: group, Label: firstRunes(label, 200),
		Method: method, Path: path, Server: to.String(), CreatedAt: nowUTC(), Body: rawBody,
	}
	data, err := encodeItem(item)
	if err != nil {
		logx.Warnf("not saving %s to send later: %v", what, err)
		return "", err
	}
	if isImage(kind) && len(data) > s.MaxPreview {
		logx.Infof("plate image %s is %d bytes, over %d: not kept to send later", label, len(data), s.MaxPreview)
		return "", ErrNotKept
	}
	lock, err := s.lockQueue(time.Time{}) // checks the folders; the hook caps PutWait itself
	if err != nil {
		logx.Warnf("cannot save %s to send later: %v", what, err)
		return "", err
	}
	defer func() { _ = lock.Unlock() }()
	suffix := "-" + kind + "-" + keyHash(key) + ".json"
	target, oldRaw := "", []byte(nil)
	for _, f := range s.Files() {
		if !strings.HasSuffix(f, suffix) {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		// Only the same server's copy is replaced: another server's waiting
		// print, or a file that cannot be read, stays as it is.
		if old, err := decodeItem(raw, filepath.Base(f)); err == nil && api.SameServer(old.Server, item.Server) {
			target, oldRaw = f, raw
			if old.CreatedAt != "" {
				item.CreatedAt = old.CreatedAt
			}
			break
		}
	}
	if target != "" {
		if data, err = encodeItem(item); err != nil {
			return "", err
		}
	} else {
		s.mu.Lock()
		s.seq = max(s.seq+1, time.Now().UnixNano())
		stamp := s.seq
		s.mu.Unlock()
		target = filepath.Join(s.Dir, fmt.Sprintf("%019d%s", stamp, suffix))
	}
	if err := s.publish(target, data, oldRaw); err != nil {
		logx.Warnf("cannot save %s to send later in %s: %v", what, s.Dir, err)
		return "", err
	}
	s.enforceCap()
	return target, nil
}

// enforceCap: past MaxItems or MaxBytes drop the oldest plate images; a
// print or a print event is never dropped, only warned about. The caller
// holds the write lock.
func (s *Store) enforceCap() {
	files := s.Files()
	sizes := map[string]int64{}
	count, total := 0, int64(0)
	for _, f := range files {
		if st, err := os.Stat(f); err == nil {
			sizes[f] = st.Size()
			count++
			total += st.Size()
		}
	}
	over := func() bool { return count > s.MaxItems || total > int64(s.MaxBytes) }
	if !over() {
		return
	}
	for _, f := range files {
		if !over() {
			break
		}
		size, ok := sizes[f]
		if !ok || !strings.Contains(filepath.Base(f), "-preview-") {
			continue
		}
		if os.Remove(f) == nil {
			count--
			total -= size
			logx.Warnf("the outbox is full: dropped the plate image %s", filepath.Base(f))
		}
	}
	if over() {
		logx.Warnf("the outbox holds %d items (%.1f MB), over its cap of %d or %d MB; prints and print events are kept",
			count, float64(total)/1e6, s.MaxItems, s.MaxBytes>>20)
	}
}

// isImage is true for the kinds that carry a job's picture (its plate
// preview, its growth frames): they wait for the print to be recorded, and
// one over MaxPreview is not kept.
func isImage(kind string) bool { return kind == "preview" || kind == "frames" }
