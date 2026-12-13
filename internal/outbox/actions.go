package outbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/logx"
)

// ClearRejected deletes every item the server refused (rejected/), under
// the write lock, and returns how many it deleted. A file it cannot
// delete stops it with an error that names the file.
func (s *Store) ClearRejected() (int, error) {
	lock, err := s.lockQueue(time.Time{})
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Unlock() }()
	deleted := 0
	for _, f := range s.RejectedFiles() {
		if err := removeFile(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return deleted, fmt.Errorf("cannot delete %s (%w); make %s writable", f, err, filepath.Dir(f))
		}
		deleted++
	}
	return deleted, nil
}

// Requeue puts the refused item name (a file in rejected/) back in the
// queue, without its refusal, so the next flush sends it again: for a
// refusal whose cause was fixed on the website. A file that is not an
// item, or one with the same name already waiting, stays where it is.
func (s *Store) Requeue(name string) error {
	if name == "" || name != filepath.Base(name) || filepath.Ext(name) != ".json" {
		return fmt.Errorf("%q is not the name of an item in the outbox", name)
	}
	lock, err := s.lockQueue(time.Time{})
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()
	from := filepath.Join(s.Dir, "rejected", name)
	raw, err := os.ReadFile(from)
	if err != nil {
		return fmt.Errorf("cannot read the refused item %s (%w)", from, err)
	}
	item, err := decodeItem(raw, name)
	if err != nil {
		return fmt.Errorf("%s is not an outbox item, so it cannot be sent again (%w); delete it", from, err)
	}
	to := filepath.Join(s.Dir, name)
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%s is already waiting to be sent", name)
	}
	// It starts again: a plate image gets all its tries back.
	item.Rejected, item.Attempts, item.LastError, item.LastAttemptAt = nil, 0, "", ""
	data, err := encodeItem(*item)
	if err != nil {
		return err
	}
	if err := s.publish(to, data, nil); err != nil {
		return fmt.Errorf("cannot put %s back in the outbox %s (%w)", name, s.Dir, err)
	}
	s.forgetNotSent(name)
	if err := removeFile(from); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is back in the outbox, but its refused copy %s could not be deleted (%w)", name, from, err)
	}
	return nil
}

// Why an item left the outbox unsent, in the NotSent record.
const (
	NotSentRefused = "refused" // the server refused it
	NotSentCleared = "cleared" // deleted while it waited: another server's
)

// notSentName is the record of items that left the outbox unsent, one
// "<why> <file name>" line each, oldest first. It starts with a dot, so it
// is never read as an item.
const notSentName = ".not-sent"

// maxNotSent is how many names the record keeps: as many as the local
// history, which asks it.
const maxNotSent = 1000

// NotSent is each item that left the outbox unsent, by file name, with
// why (NotSentRefused or NotSentCleared). The local history asks it: an
// item whose file is gone was sent unless it is named here, even after
// its refused copy was deleted.
func (s *Store) NotSent() map[string]string {
	out := map[string]string{}
	for _, line := range s.notSentLines() {
		if why, name, ok := strings.Cut(line, " "); ok && name != "" {
			out[name] = why
		}
	}
	return out
}

// noteNotSent adds names to the record, keeping the newest maxNotSent.
// The caller holds the write lock. A record that cannot be written is
// logged: the item itself was moved or deleted all the same.
func (s *Store) noteNotSent(names []string, why string) {
	if len(names) == 0 {
		return
	}
	lines := s.notSentLines()
	for _, n := range names {
		lines = append(lines, why+" "+n)
	}
	s.writeNotSent(lines[max(0, len(lines)-maxNotSent):])
}

// forgetNotSent drops name from the record: it waits to be sent again.
// The caller holds the write lock.
func (s *Store) forgetNotSent(name string) {
	lines := s.notSentLines()
	kept := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { _, n, _ := strings.Cut(l, " "); return n == name })
	if len(kept) != len(lines) {
		s.writeNotSent(kept)
	}
}

func (s *Store) notSentLines() []string {
	raw, err := os.ReadFile(filepath.Join(s.Dir, notSentName))
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(strings.Split(string(raw), "\n"), func(l string) bool { return l == "" })
}

func (s *Store) writeNotSent(lines []string) {
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	path := filepath.Join(s.Dir, notSentName)
	if err := writeFile(path, []byte(b.String())); err != nil {
		logx.Warnf("could not write %s (%v); the status screen may show a print that was not sent as sent", path, err)
	}
}
