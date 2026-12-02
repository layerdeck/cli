package outbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/logx"
)

// PythonDir is the Python outbox: the folder "outbox" next to its config.
func PythonDir(pythonConfigPath string) string {
	return filepath.Join(filepath.Dir(pythonConfigPath), "outbox")
}

const (
	importMarker   = ".python-imported"
	importProgress = ".python-import-progress"
)

// pythonItems lists a Python outbox folder's items; a folder that does not
// exist has none, one that cannot be read is an error.
func pythonItems(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// copiedBefore is what an earlier, incomplete import copied. Only a missing
// progress file means nothing was copied before: one that cannot be read, or
// that is not a list of item names, is an error, never an empty list, or an
// item copied, sent and removed meanwhile would be copied and sent again.
func (s *Store) copiedBefore() (map[string]bool, error) {
	path := filepath.Join(s.Dir, importProgress)
	done := map[string]bool{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return done, nil
	}
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		if !strings.HasSuffix(line, ".json") || strings.ContainsAny(line, "\r\x00") {
			return nil, fmt.Errorf("%s holds a line that is not an item name", path)
		}
		done[line] = true
	}
	return done, nil
}

func (s *Store) rememberCopied(done map[string]bool) error {
	lines := make([]string, 0, len(done))
	for name := range done {
		lines = append(lines, name)
	}
	sort.Strings(lines)
	return fsx.WriteAtomic(filepath.Join(s.Dir, importProgress), []byte(strings.Join(lines, "\n")+"\n"))
}

// ImportPython is ImportPythonBy with no deadline: the whole Python outbox
// is copied in one run (listen, the outbox command).
func (s *Store) ImportPython(pyDir string) (int, error) {
	return s.ImportPythonBy(pyDir, time.Time{})
}

// refuseServer is the rejected/ record of a Python item whose server cannot
// be used (a user name or password, a query, plain http to another
// machine): it is never sent, and its address is kept only as api.Shown
// gives it, so no credential is copied.
func refuseServer(item *Item, why error) ([]byte, error) {
	copied := *item
	copied.Server = api.Shown(item.Server)
	copied.Rejected = &Rejection{
		Response: map[string]any{"message": firstRunes("not sent: "+why.Error(), maxField)},
		At:       nowUTC(),
	}
	return encodeItem(copied)
}

// ImportPythonBy copies, once, the Python outbox's items (waiting ones and
// rejected/) into this store, under Python's own lock and the write lock.
// It never changes Python's files or folder: the lock is fsx.LockForeign,
// which neither chmods the folder nor refuses a symlink to a folder this
// user owns.
//
// Every item whose server parses is copied: Flush sends an item only to
// its own server. An item whose server api.ParseServer refuses goes to
// rejected/ with that server shown without its user name, password or
// query (refuseServer). An item that is not valid JSON (Python's NaN is
// valid), not an outbox item, or names no server is skipped: Python's own
// flush would move it to rejected/.
//
// Each item's receipt is made durable before the item is copied, so an
// item that was copied, sent and removed is never copied again, even after
// a crash; a crash between the two leaves that one item in Python's outbox
// only (Python keeps its files). With deadline set (not zero), the two
// lock waits end by it (and by ImportWait), and the copying stops at it:
// what is left is copied on the next run. The done marker is written only
// after a scan that saw at least one .json item and read everything, and
// only after it is durable is the progress file removed. The marker is
// looked at again under the locks, so two importers never both copy.
//
// No folder yet, or an empty one (Python makes it on every flush, so it
// may hold only .lock), is nothing to import now, and no marker: a queue
// Python makes later is still copied.
func (s *Store) ImportPythonBy(pyDir string, deadline time.Time) (int, error) {
	marker := filepath.Join(s.Dir, importMarker)
	if _, err := os.Stat(marker); err == nil {
		return 0, nil
	}
	mark := func() error {
		if err := writeFile(marker, []byte(nowUTC()+"\n")); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(s.Dir, importProgress)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			logx.Warnf("cannot remove %s (%v); the import is done all the same", importProgress, err)
		}
		return nil
	}
	st, err := os.Stat(pyDir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("cannot look at the Python outbox %s (%w); it is tried again next time", pyDir, err)
	case !st.IsDir():
		return 0, nil // not a queue Python wrote; looked at again next time
	}
	// One limit for both lock waits together: ImportWait from now, and never
	// past deadline.
	limit := time.Now().Add(s.ImportWait)
	if !deadline.IsZero() && deadline.Before(limit) {
		limit = deadline
	}
	pyLock, err := fsx.LockForeign(filepath.Join(pyDir, ".lock"), max(0, time.Until(limit)))
	if err != nil {
		return 0, fmt.Errorf("the Python outbox %s is busy (%w); it is tried again next time", pyDir, err)
	}
	defer func() { _ = pyLock.Unlock() }()
	lock, err := s.lockQueue(limit)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Unlock() }()
	if _, err := os.Stat(marker); err == nil {
		return 0, nil // another importer finished while this one waited
	}

	done, err := s.copiedBefore()
	if err != nil {
		logx.Warnf("cannot use the list of items already copied from the Python outbox (%v); nothing is copied until it can be read; "+
			"make %s readable, or delete it only if you are sure no item was copied, and it is tried again next time", err, importProgress)
		return 0, fmt.Errorf("the record of copied items %s cannot be used (%w); it is tried again next time", importProgress, err)
	}
	// seen counts the items this import has met, now or in an earlier
	// incomplete run. Python 1.6.12 makes its outbox folder on every flush,
	// so an empty folder (or one with only .lock) is normal and is not a
	// finished import: no marker until at least one item was seen.
	n, missed, seen := 0, 0, len(done)
	for _, sub := range []string{"", "rejected"} {
		srcs, err := pythonItems(filepath.Join(pyDir, sub))
		if err != nil {
			logx.Warnf("cannot list %s (%v); it is tried again next time", filepath.Join(pyDir, sub), err)
			missed++
			continue
		}
		seen += len(srcs)
		for _, src := range srcs {
			rel := filepath.ToSlash(filepath.Join(sub, filepath.Base(src)))
			if done[rel] {
				continue
			}
			if !deadline.IsZero() && !time.Now().Before(deadline) {
				if n > 0 {
					logx.Infof("copied %d saved items from the Python outbox %s so far; the rest is copied next run", n, pyDir)
				}
				return n, fmt.Errorf("the copy of the Python outbox %s stopped at its time limit after %d items; the rest is copied next run", pyDir, n)
			}
			raw, err := os.ReadFile(src)
			if err != nil {
				logx.Warnf("cannot read %s in the Python outbox (%v); it is tried again next time", rel, err)
				missed++
				continue
			}
			item, err := decodeItem(raw, rel)
			if err != nil || item.Server == "" {
				continue // not an item Python would send either
			}
			dst := filepath.Join(s.Dir, sub, filepath.Base(src))
			if _, err := api.ParseServer(item.Server); err != nil {
				dst = filepath.Join(s.Dir, "rejected", filepath.Base(src))
				if raw, err = refuseServer(item, err); err != nil {
					continue
				}
				logx.Warnf("saved %s %s from the Python outbox names a server that cannot be used (%s); kept in %s, never sent",
					item.Kind, itemName(item, rel), api.Shown(item.Server), filepath.Dir(dst))
			}
			if _, err := os.Stat(dst); err == nil {
				continue
			}
			// The receipt first: once it is durable the item may be sent.
			done[rel] = true
			if err := s.rememberCopied(done); err != nil {
				return n, err
			}
			if err := s.publish(dst, raw, nil); err != nil {
				delete(done, rel)
				return n, errors.Join(err, s.rememberCopied(done))
			}
			n++
		}
	}
	if n > 0 {
		logx.Infof("copied %d saved items from the Python outbox %s; it is left as it was", n, pyDir)
	}
	if missed > 0 {
		return n, fmt.Errorf("%d things in the Python outbox %s could not be read; they are tried again next time", missed, pyDir)
	}
	if seen == 0 {
		return 0, nil // an empty Python outbox: looked at again next time
	}
	return n, mark()
}
