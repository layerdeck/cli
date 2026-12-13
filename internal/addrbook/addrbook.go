// Package addrbook keeps the address where each printer last proved itself
// (its pinned certificate and its access code worked there), in the state
// folder, never in the config. A printer that moved is found by its
// announcement once; after that the daemon tries the learned address first,
// until it stops answering.
package addrbook

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/state"
)

// FileName is the book's file in the state folder.
const FileName = "addresses.json"

const version = 1

// Path is the book in the state folder.
func Path() string { return filepath.Join(state.Dir(), FileName) }

// Book is the learned addresses in one file. It is safe for concurrent
// use: every watcher of the daemon shares one. Each call reads the file
// afresh, so it holds no copy that could go stale.
type Book struct {
	path   string
	mu     sync.Mutex
	warned bool // a broken file was logged
}

// Open is the book at path. Nothing is read until it is used.
func Open(path string) *Book { return &Book{path: path} }

type entry struct {
	Address   string `json:"address"`
	LearnedAt string `json:"learned_at"`
}

type file struct {
	Version  int              `json:"version"`
	Printers map[string]entry `json:"printers"`
}

// Get is the address learned for serial, "" for none. A nil book has none.
func (b *Book) Get(serial string) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.read().Printers[key(serial)].Address
}

// Set keeps address as where serial was reached at at.
func (b *Book) Set(serial, address string, at time.Time) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.read()
	f.Printers[key(serial)] = entry{Address: address, LearnedAt: at.UTC().Format("2006-01-02T15:04:05Z")}
	return b.write(f)
}

// Forget drops what was learned for serial. With nothing learned, the file
// is not written.
func (b *Book) Forget(serial string) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f := b.read()
	if _, ok := f.Printers[key(serial)]; !ok {
		return nil
	}
	delete(f.Printers, key(serial))
	return b.write(f)
}

// key is a serial without regard to case, as announcements are matched.
func key(serial string) string { return strings.ToUpper(serial) }

// read is the file's contents. A missing file is empty; so is one that
// cannot be read or is not the book, which is logged once.
func (b *Book) read() file {
	empty := file{Version: version, Printers: map[string]entry{}}
	raw, err := os.ReadFile(b.path)
	if errors.Is(err, fs.ErrNotExist) {
		return empty
	}
	var f file
	if err == nil {
		err = json.Unmarshal(raw, &f)
	}
	if err == nil && f.Version != version {
		err = errors.New("it is not version 1")
	}
	for _, e := range f.Printers {
		// The file is ours, but an address goes into logs and dials.
		if addr, perr := netip.ParseAddr(e.Address); err == nil && (perr != nil || addr.Zone() != "") {
			err = errors.New("it holds an address that is not an IP address")
		}
	}
	if err != nil {
		if !b.warned {
			b.warned = true
			logx.Warnf("cannot use the learned printer addresses in %s (%v); starting from none, and the file is replaced "+
				"once a printer is found", b.path, err)
		}
		return empty
	}
	if f.Printers == nil {
		f.Printers = map[string]entry{}
	}
	return f
}

func (b *Book) write(f file) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(b.path, append(data, '\n'))
}
