package outbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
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
	item.Rejected = nil
	data, err := encodeItem(*item)
	if err != nil {
		return err
	}
	if err := s.publish(to, data, nil); err != nil {
		return fmt.Errorf("cannot put %s back in the outbox %s (%w)", name, s.Dir, err)
	}
	if err := removeFile(from); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is back in the outbox, but its refused copy %s could not be deleted (%w)", name, from, err)
	}
	return nil
}
