package addrbook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/state"
)

func TestTheBookIsInTheStateFolder(t *testing.T) {
	if Path() != filepath.Join(state.Dir(), "addresses.json") {
		t.Fatalf("Path = %q", Path())
	}
}

func TestAnAddressIsKeptAndForgotten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "addresses.json")
	b := Open(path)
	if got := b.Get("01P00A000000001"); got != "" {
		t.Fatalf("Get on no file = %q", got)
	}
	at := time.Date(2026, 12, 13, 10, 0, 0, 0, time.FixedZone("CET", 3600))
	if err := b.Set("01P00A000000001", "192.168.1.77", at); err != nil {
		t.Fatal(err)
	}
	if got := Open(path).Get("01p00a000000001"); got != "192.168.1.77" {
		t.Fatalf("Get after Set, from another book = %q", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Version  int `json:"version"`
		Printers map[string]struct {
			Address   string `json:"address"`
			LearnedAt string `json:"learned_at"`
		} `json:"printers"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if e := file.Printers["01P00A000000001"]; file.Version != 1 || e.Address != "192.168.1.77" || e.LearnedAt != "2026-12-13T09:00:00Z" {
		t.Fatalf("file = %s", raw)
	}
	// Windows has no Unix modes: os.Stat reports 0666 for any file there.
	if info, err := os.Stat(path); err != nil || (info.Mode().Perm()&0o077 != 0 && runtime.GOOS != "windows") {
		t.Fatalf("the file is not private: %v %v", info.Mode(), err)
	}
	if err := b.Forget("01P00A000000001"); err != nil {
		t.Fatal(err)
	}
	if got := b.Get("01P00A000000001"); got != "" {
		t.Fatalf("Get after Forget = %q", got)
	}
	// Forgetting what is not there writes nothing and is no error.
	if err := Open(filepath.Join(t.TempDir(), "none.json")).Forget("SN"); err != nil {
		t.Fatal(err)
	}
}

func TestABrokenFileReadsAsEmptyAndIsLoggedOnce(t *testing.T) {
	var log bytes.Buffer
	t.Cleanup(logx.SetOutput(&log))
	for _, data := range []string{"{not json", `{"version":2,"printers":{"SN1":{"address":"192.168.1.77"}}}`,
		`{"version":1,"printers":{"SN1":{"address":"printer.local; rm -rf ~"}}}`} {
		log.Reset()
		path := filepath.Join(t.TempDir(), "addresses.json")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		b := Open(path)
		// Read twice: the second read logs nothing more.
		for range 2 {
			if b.Get("SN1") != "" {
				t.Fatalf("%s: a broken file gave an address", data)
			}
		}
		if n := strings.Count(log.String(), path); n != 1 {
			t.Fatalf("%s: logged %d times:\n%s", data, n, log.String())
		}
		// A write replaces it.
		if err := b.Set("SN2", "192.168.1.78", time.Now()); err != nil || Open(path).Get("SN2") != "192.168.1.78" {
			t.Fatalf("%s: Set over a broken file: %v", data, err)
		}
	}
}

func TestSetsFromManyWatchersAllLand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "addresses.json")
	b := Open(path)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if err := b.Set(fmt.Sprintf("SN%d", i), fmt.Sprintf("192.168.1.%d", 10+i), time.Now()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for i := range 16 {
		if got := Open(path).Get(fmt.Sprintf("SN%d", i)); got != fmt.Sprintf("192.168.1.%d", 10+i) {
			t.Fatalf("SN%d = %q", i, got)
		}
	}
}

// A file that exists but cannot be read now (EACCES, EIO) is not an empty
// book: writing would drop every address learned. Nothing is written; the
// failure is logged once, and the next call reads the file again.
func TestAFileThatCannotBeReadIsNeverOverwritten(t *testing.T) {
	var log bytes.Buffer
	t.Cleanup(logx.SetOutput(&log))
	path := filepath.Join(t.TempDir(), "addresses.json")
	b := Open(path)
	if err := b.Set("SN1", "192.168.1.77", time.Now()); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b.readFile = func(string) ([]byte, error) {
		return nil, &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES}
	}
	if err := b.Set("SN2", "192.168.1.78", time.Now()); err == nil {
		t.Fatal("Set over a file it could not read")
	}
	if err := b.Forget("SN1"); err == nil {
		t.Fatal("Forget in a file it could not read")
	}
	if got := b.Get("SN1"); got != "" {
		t.Fatalf("Get = %q from a file it could not read", got)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
		t.Fatalf("the file changed: %s, %v", after, err)
	}
	if n := strings.Count(log.String(), "cannot read the learned printer addresses"); n != 1 {
		t.Fatalf("logged %d times:\n%s", n, log.String())
	}
	b.readFile = nil
	if got := b.Get("SN1"); got != "192.168.1.77" {
		t.Fatalf("Get = %q once the file reads again", got)
	}
	if err := b.Set("SN2", "192.168.1.78", time.Now()); err != nil || b.Get("SN1") != "192.168.1.77" {
		t.Fatalf("Set once the file reads again: %v; SN1 %q", err, b.Get("SN1"))
	}
}
