package update

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/layerdeck/cli/internal/release"
)

// FileSHA256 is a file's SHA-256, in hex.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Verified is one target checked against a manifest.
type Verified struct {
	Target
	SHA256 string // the file's
	Want   string // the manifest's
	Err    error  // why it could not be read; nil when read
}

// OK is whether the file is the release's.
func (v Verified) OK() bool { return v.Err == nil && v.SHA256 == v.Want }

// Verify checks each target against release m. A Windows launcher that
// is not there is skipped: it is only needed by the scheduled task.
func Verify(targets []Target, m release.Manifest) []Verified {
	var out []Verified
	for i, t := range targets {
		v := Verified{Target: t, Want: m.Files[t.Asset]}
		v.SHA256, v.Err = FileSHA256(t.Path)
		if i > 0 && errors.Is(v.Err, fs.ErrNotExist) {
			continue
		}
		if v.Err == nil && v.Want == "" {
			v.Err = fmt.Errorf("the manifest of %s lists no %s", m.Version, t.Asset)
		}
		out = append(out, v)
	}
	return out
}
