// Package state is the folder the client writes while it runs, apart from
// the config: the outbox and a pending link now; learned printer
// addresses, update times and the local history in later phases. It is
// private (0700, files 0600). A server change clears the old server's
// records in it, and nothing else.
package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

// SocketName is the control socket's file name. When XDG_RUNTIME_DIR is
// unset, and on macOS, the socket lives in this folder (Task 22); Clear
// leaves it, because it is a running daemon's, not state.
const SocketName = "control.sock"

// QueueLockName is the outbox's write lock. Every change to the queue
// holds it (outbox.Store, Task 19), and so does a server switch from
// before it saves the config until Clear is done. It is never deleted, so
// every process always locks the same file.
const QueueLockName = ".put.lock"

// itemFormat is outbox.Format (Task 19): the mark of an outbox item.
const itemFormat = "layerdeck-outbox"

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

// Dir is $XDG_STATE_HOME/layerdeck (else ~/.local/state/layerdeck) on
// Linux, ~/Library/Application Support/Layerdeck on macOS, and
// %LOCALAPPDATA%\Layerdeck\state on Windows.
func Dir() string {
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home(), "AppData", "Local")
		}
		return filepath.Join(base, "Layerdeck", "state")
	case "darwin":
		return filepath.Join(home(), "Library", "Application Support", "Layerdeck")
	}
	if x := os.Getenv("XDG_STATE_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "layerdeck")
	}
	return filepath.Join(home(), ".local", "state", "layerdeck")
}

// Ensure creates the folder, private, and refuses one that is a symlink,
// not a folder, or another user's.
func Ensure() (string, error) {
	dir := Dir()
	return dir, fsx.PrivateDir(dir)
}

// OutboxDir is the outbox inside the state folder.
func OutboxDir() string { return filepath.Join(Dir(), "outbox") }

// absolute is path made absolute and clean, or path when that fails.
func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// PendingPath is where the config at configPath keeps a pending link it
// cannot hold itself (a read-only config with a token_file, Task 17): one
// file per config, so two configs that share this folder never read or
// remove each other's claim.
func PendingPath(configPath string) string {
	sum := sha256.Sum256([]byte(absolute(configPath)))
	return filepath.Join(Dir(), "pending_link-"+hex.EncodeToString(sum[:])[:16]+".json")
}

// ConfigLockPath is the lock of the config at configPath when the config's
// own folder is another user's, so no lock can go beside it: one file per
// config, named from its absolute path.
func ConfigLockPath(configPath string) string {
	sum := sha256.Sum256([]byte(absolute(configPath)))
	return filepath.Join(Dir(), "config_lock-"+hex.EncodeToString(sum[:])[:16]+".lock")
}

// LockQueue checks the state folder and every folder down to the outbox
// (fsx.PrivateTree), then takes the outbox's write lock, waiting at most
// wait. A server switch takes it before it saves the config and hands it
// to Clear, so no writer saves between the two.
func LockQueue(wait time.Duration) (*fsx.Lock, error) {
	if err := fsx.PrivateTree(Dir(), OutboxDir()); err != nil {
		return nil, err
	}
	return fsx.TryLock(filepath.Join(OutboxDir(), QueueLockName), wait)
}

// ClearOptions says what a server change clears.
type ClearOptions struct {
	// Owns says whether a recorded server is the old one. state does not
	// parse addresses; the caller passes api.SameServer against it.
	Owns func(server string) bool
	// Config is the config file whose pending link goes, when it was
	// recorded for the old server.
	Config string
	// Keep are folders whose items stay whatever their server: Python's
	// outbox, when the config and state folders coincide and it is this
	// outbox too.
	Keep []string
}

// record is what Clear reads of a file: an outbox item's format and
// server, or a pending link's config and server.
type record struct {
	Format string `json:"format"`
	Server string `json:"server"`
	Config string `json:"config"`
}

func readRecord(path string) (record, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return record{}, false
	}
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return record{}, false
	}
	return r, true
}

func sameDir(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	return err == nil && os.SameFile(ai, bi)
}

// Clear removes what clearly belongs to the old server: each outbox item,
// waiting and rejected, that reads as an item and whose server o.Owns
// accepts, and this config's pending link when it was recorded for that
// server. It returns how many items it removed.
//
// It removes nothing else: not a config file (the config and state folders
// may be one folder), not Python's config or queue, not a migration
// receipt, not another server's item or one it cannot read, not a lock
// file (unlinking a held lock would let the next process lock another
// file), not the control socket. held is the lock from LockQueue: the
// switch holds it across the config save and this call. A state folder,
// outbox or rejected/ that is a symlink, not a folder, or another user's
// is refused before anything is read.
func Clear(held *fsx.Lock, o ClearOptions) (int, error) {
	if held == nil || o.Owns == nil {
		return 0, errors.New("state.Clear needs the queue lock from state.LockQueue and the old server")
	}
	outbox := OutboxDir()
	folders := []string{outbox, filepath.Join(outbox, "rejected")}
	for _, dir := range append([]string{Dir()}, folders...) {
		if err := fsx.CheckDir(dir); err != nil {
			return 0, err
		}
	}
	if o.Config != "" {
		path := PendingPath(o.Config)
		if r, ok := readRecord(path); ok && r.Config == absolute(o.Config) && o.Owns(r.Server) {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return 0, err
			}
		}
	}
	for _, keep := range o.Keep {
		if sameDir(outbox, keep) {
			return 0, nil
		}
	}
	dropped := 0
	for _, dir := range folders {
		entries, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return dropped, err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.Type().IsRegular() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			path := filepath.Join(dir, name)
			if r, ok := readRecord(path); !ok || r.Format != itemFormat || !o.Owns(r.Server) {
				continue
			}
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return dropped, err
			}
			dropped++
		}
	}
	return dropped, nil
}
