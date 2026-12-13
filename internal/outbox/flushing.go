package outbox

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/layerdeck/cli/internal/fsx"
)

// Flushing reports whether a flush is under way, in this process or
// another: one holds the folder's flush lock. A folder that does not
// exist yet has no flush.
func (s *Store) Flushing() bool {
	if _, err := os.Stat(s.Dir); errors.Is(err, fs.ErrNotExist) {
		return false
	}
	lock, err := fsx.TryLock(filepath.Join(s.Dir, ".lock"), 0)
	if err != nil {
		return true
	}
	_ = lock.Unlock()
	return false
}
