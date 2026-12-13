// Package history is the local history: each print this computer sent
// from the slicer and each job its daemon saw a printer end, one JSON
// line each, in history.jsonl in the state folder. The status screen
// shows it; nothing is read from the server for it. It keeps the newest
// MaxEntries, is private to the user (0600 in the 0700 state folder), and
// is cleared on a server change and on unlink, because it belongs to the
// account it was recorded for.
package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
)

const (
	// FileName is the history in the state folder.
	FileName = "history.jsonl"
	// lockName is its write lock beside it. It is never deleted, so every
	// process always locks the same file.
	lockName = ".history.lock"
	// MaxEntries is how many entries are kept: the oldest go first.
	MaxEntries = 1000
	// lockWait bounds the wait for another writer, which holds the lock
	// for milliseconds.
	lockWait = 2 * time.Second
	// maxLine bounds one line read back: an entry is a few hundred bytes,
	// so a longer line is dropped.
	maxLine = 64 << 10
)

// Where an entry came from.
const (
	FromSlicer  = "slicer"  // the hook recorded a print it sent, or saved to send
	FromPrinter = "printer" // the daemon saw a printer end a job
)

// Entry is one print. At is when it was recorded, RFC 3339 UTC. Result is
// a printer's job result (completed, failed, cancelled) and "" for a
// print from the slicer, which has not run yet. Outbox is a slicer
// print's outbox item (its file name): while that file waits in the
// outbox, the print is still waiting to be sent. Server is the server
// the entry was recorded for, when the writer knows it.
type Entry struct {
	At      string   `json:"at"`
	From    string   `json:"from"`
	Title   string   `json:"title"`
	Printer string   `json:"printer,omitempty"`
	Result  string   `json:"result,omitempty"`
	Grams   *float64 `json:"grams,omitempty"`
	Outbox  string   `json:"outbox,omitempty"`
	Server  string   `json:"server,omitempty"`
}

// Path is the history in the state folder.
func Path() string { return filepath.Join(state.Dir(), FileName) }

func lock() (*fsx.Lock, error) {
	return fsx.TryLock(filepath.Join(state.Dir(), lockName), lockWait)
}

// ErrOtherAccount is AppendIf's answer for an entry that no longer
// belongs to the account the history is kept for.
var ErrOtherAccount = errors.New("the entry belongs to another account")

// Append adds e, stamped now when At is empty, under the history's lock,
// so two writers never lose each other's entry. Under MaxEntries the line
// is added at the end; at the limit (or after a bad line) the file is
// replaced atomically without the oldest entries.
func Append(e Entry) error { return AppendIf(e, nil) }

// AppendIf is Append when current, asked under the history's lock, says e
// still belongs to this computer's account (nil is always). A server
// change and an unlink change the config before they Clear under the same
// lock, so an entry of the old account is either refused here or added
// before the Clear removes it. It is ErrOtherAccount when refused.
func AppendIf(e Entry, current func() bool) error {
	if e.At == "" {
		e.At = time.Now().UTC().Format(time.RFC3339)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l, err := lock()
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	if current != nil && !current() {
		return ErrOtherAccount
	}
	lines, whole, err := readLines()
	if err != nil {
		return err
	}
	if len(lines) < MaxEntries && whole {
		return appendLine(line)
	}
	lines = append(lines, line)
	if extra := len(lines) - MaxEntries; extra > 0 {
		lines = lines[extra:]
	}
	var b bytes.Buffer
	for _, l := range lines {
		b.Write(l)
		b.WriteByte('\n')
	}
	return fsx.WriteAtomic(Path(), b.Bytes())
}

// appendLine adds one line at the end of the history, flushed to disk.
func appendLine(line []byte) error {
	if _, err := state.Ensure(); err != nil {
		return err
	}
	f, err := os.OpenFile(Path(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// readLines is every line of the history that holds an entry, oldest
// first; none when there is no history yet. whole is false when a line
// was dropped, or the last one has no end: then the next write replaces
// the file rather than adding to it.
func readLines() (lines [][]byte, whole bool, err error) {
	raw, err := os.ReadFile(Path())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	whole = len(raw) == 0 || raw[len(raw)-1] == '\n'
	for rest := raw; len(rest) > 0; {
		var line []byte
		line, rest, _ = bytes.Cut(rest, []byte{'\n'})
		line = bytes.TrimSuffix(line, []byte{'\r'})
		var e Entry
		// A line another version wrote badly, or one far too long for an
		// entry, is dropped, not fatal.
		if len(line) > maxLine || json.Unmarshal(line, &e) != nil {
			whole = false
			continue
		}
		lines = append(lines, line)
	}
	return lines, whole, nil
}

// Read is the history, newest first.
func Read() ([]Entry, error) {
	lines, _, err := readLines()
	out := make([]Entry, 0, len(lines))
	for i := len(lines) - 1; i >= 0; i-- {
		var e Entry
		if json.Unmarshal(lines[i], &e) == nil {
			out = append(out, e)
		}
	}
	return out, err
}

// Clear removes the history: the server changed or this computer was
// unlinked, so it was another account's.
func Clear() error {
	l, err := lock()
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	if err := os.Remove(Path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
