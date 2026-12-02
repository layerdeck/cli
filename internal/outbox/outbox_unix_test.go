//go:build unix

package outbox

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/fsx"
)

// Put checks the whole state root, not only the outbox folder: a symlink
// at the root, or at the outbox under a real root, redirects nothing.
func TestPutRefusesASymlinkedStateRootOrOutbox(t *testing.T) {
	for _, linked := range []string{"the state root", "the outbox"} {
		t.Run(linked, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			if err := os.Mkdir(target, 0o700); err != nil {
				t.Fatal(err)
			}
			root := filepath.Join(t.TempDir(), "state")
			if linked == "the state root" {
				if err := os.Symlink(target, root); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.Mkdir(root, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(root, "outbox")); err != nil {
					t.Fatal(err)
				}
			}
			s, _ := newStore(t)
			s.Dir, s.Root = filepath.Join(root, "outbox"), root
			var unsafe *fsx.UnsafeDirError
			if _, err := s.Put("print", "k", "POST", "/v1/prints", map[string]any{}, "https://x.example", "k", ""); !errors.As(err, &unsafe) {
				t.Fatalf("Put = %v, want an UnsafeDirError", err)
			}
			if _, err := s.lockQueue(time.Time{}); !errors.As(err, &unsafe) {
				t.Errorf("lockQueue = %v, want an UnsafeDirError", err)
			}
			if entries, _ := os.ReadDir(target); len(entries) != 0 {
				t.Errorf("%d entries were written through the symlink", len(entries))
			}
		})
	}
}
