// Package addrbook keeps the address where each printer last proved itself
// (its pinned certificate and its access code worked there), in the state
// folder, never in the config. A printer that moved is found by its
// announcement once; after that the daemon tries the learned address first,
// until it stops answering.
package addrbook

import (
	"encoding/json"
	"errors"
	"fmt"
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
	// unreadable: a file that could not be read was logged; it is said
	// again only after a read works.
	unreadable bool
	readFile   func(string) ([]byte, error) // nil is os.ReadFile; tests swap it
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
	f, _ := b.read()
	return f.Printers[key(serial)].Address
}

// Set keeps address as where serial was reached at at. A file that exists
// but cannot be read is not written.
func (b *Book) Set(serial, address string, at time.Time) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f, err := b.read()
	if err != nil {
		return err
	}
	f.Printers[key(serial)] = entry{Address: address, LearnedAt: at.UTC().Format("2006-01-02T15:04:05Z")}
	return b.write(f)
}

// Forget drops what was learned for serial. With nothing learned, or a
// file that exists but cannot be read, the file is not written.
func (b *Book) Forget(serial string) error {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	f, err := b.read()
	if err != nil {
		return err
	}
	if _, ok := f.Printers[key(serial)]; !ok {
		return nil
	}
	delete(f.Printers, key(serial))
	return b.write(f)
}

// key is a serial without regard to case, as announcements are matched.
func key(serial string) string { return strings.ToUpper(serial) }

// read is the file's contents. A missing file is empty; so is one that is
// not the book, which is logged once, and which the next write replaces. A
// file that exists but cannot be read (EACCES, EIO) is empty with an
// error: it may hold every learned address, so it must not be written
// over. That is logged once, and read again on the next call.
func (b *Book) read() (file, error) {
	empty := file{Version: version, Printers: map[string]entry{}}
	readFile := b.readFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	raw, err := readFile(b.path)
	if errors.Is(err, fs.ErrNotExist) {
		b.unreadable = false
		return empty, nil
	}
	if err != nil {
		if !b.unreadable {
			b.unreadable = true
			logx.Warnf("cannot read the learned printer addresses in %s (%v); not using or changing them until it can be read",
				b.path, err)
		}
		return empty, fmt.Errorf("cannot read the learned printer addresses in %s (%w)", b.path, err)
	}
	b.unreadable = false
	var f file
	err = json.Unmarshal(raw, &f)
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
		return empty, nil
	}
	if f.Printers == nil {
		f.Printers = map[string]entry{}
	}
	return f, nil
}

func (b *Book) write(f file) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(b.path, append(data, '\n'))
}
