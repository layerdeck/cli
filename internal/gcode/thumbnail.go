package gcode

import (
	"bytes"
	"encoding/base64"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// OrcaSlicer, PrusaSlicer and Bambu Studio (for a printer profile that asks
// for it) embed base64 plate thumbnails at the head of the G-code:
//
//	; thumbnail begin 300x300 12345
//	; iVBORw0KGgo...
//	; thumbnail end
//
// with thumbnail_JPG and thumbnail_QOI variants, often in several sizes.
// The server keeps one PNG or JPEG. QOI is skipped: no browser shows it.

const (
	MaxPreviewBytes    = 256 * 1024 // the server refuses a larger preview
	PreviewMinSide     = 128        // the smallest thumbnail at least this big is preferred
	ThumbnailScanBytes = 4 * 1024 * 1024
)

var (
	// Python's bytes patterns: \s is [\t\n\v\f\r ], which RE2's \s is not
	// (no \v). IGNORECASE on bytes is ASCII only; none of these letters has
	// a non-ASCII case fold in RE2 (only k and s do).
	thumbBeginRE = regexp.MustCompile(`(?i)^;[\t\n\v\f\r ]*thumbnail(?:_(PNG|JPG|QOI))?[\t\n\v\f\r ]+begin[\t\n\v\f\r ]+(\d+)x(\d+)\b`)
	thumbEndRE   = regexp.MustCompile(`(?i)^;[\t\n\v\f\r ]*thumbnail(?:_(?:PNG|JPG|QOI))?[\t\n\v\f\r ]+end\b`)
)

// Preview is a print's preview as the payload carries it. Kind is
// "thumbnail" (from the slicer) or "rendered" (drawn from the toolpath).
type Preview struct {
	ContentType string `json:"content_type"`
	DataB64     string `json:"data_b64"`
	Kind        string `json:"kind"`
}

// Thumbnail is one complete thumbnail block.
type Thumbnail struct {
	Kind          string // PNG, JPG or QOI, as the begin marker named it
	Width, Height int
	DataB64       string
}

// ReadThumbnails returns every complete thumbnail block at the head of the
// file, in file order. Reading stops at the first G-code command or after
// ThumbnailScanBytes; a block either cuts off is left out.
func ReadThumbnails(path string) ([]Thumbnail, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var found []Thumbnail
	var current *Thumbnail
	var parts []string
	read := 0
	err = eachLine(f, func(raw []byte) bool {
		read += len(raw)
		if read > ThumbnailScanBytes {
			return false
		}
		line := bytes.Trim(raw, pyfmt.ASCIISpace)
		if len(line) == 0 {
			return true
		}
		if line[0] != ';' { //tui-text:allow G-code's comment mark
			return false // the first command: thumbnails come before it
		}
		if current == nil {
			if m := thumbBeginRE.FindSubmatch(line); m != nil {
				kind := "PNG"
				if len(m[1]) > 0 {
					kind = strings.ToUpper(string(m[1]))
				}
				// bigAtoi: a size too large for an int is still a block,
				// as Python's int() reads it.
				current = &Thumbnail{Kind: kind, Width: bigAtoi(m[2]), Height: bigAtoi(m[3])}
				parts = parts[:0]
			}
			return true
		}
		if thumbEndRE.Match(line) {
			current.DataB64 = strings.Join(parts, "")
			found = append(found, *current)
			current = nil
			return true
		}
		parts = append(parts, string(bytes.Trim(line[1:], pyfmt.ASCIISpace)))
		return true
	})
	return found, err
}

// previewOrder is the PNG and JPEG thumbnails, best first: those at least
// PreviewMinSide on their short side, smallest first, then the smaller
// ones, largest first.
func previewOrder(thumbs []Thumbnail) []Thumbnail {
	var big, small []Thumbnail
	for _, t := range thumbs {
		if t.Kind != "PNG" && t.Kind != "JPG" {
			continue
		}
		if min(t.Width, t.Height) >= PreviewMinSide {
			big = append(big, t)
		} else {
			small = append(small, t)
		}
	}
	sort.SliceStable(big, func(a, b int) bool { return area(big[a]) < area(big[b]) })
	sort.SliceStable(small, func(a, b int) bool { return area(small[a]) > area(small[b]) })
	return append(big, small...)
}

// area is width × height without overflowing an int.
func area(t Thumbnail) float64 { return float64(t.Width) * float64(t.Height) }

// decodePreview is the content type and bytes of one thumbnail, or false
// when it is not strict base64, is empty, is over MaxPreviewBytes, or does
// not start like a PNG or a JPEG. Go's decoder skips "\r" and "\n";
// Python's b64decode(validate=True) refuses them, so they are refused here.
func decodePreview(dataB64 string) (string, []byte, bool) {
	if strings.ContainsAny(dataB64, "\r\n") {
		return "", nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(dataB64)
	if err != nil || len(raw) == 0 || len(raw) > MaxPreviewBytes {
		return "", nil, false
	}
	switch {
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", raw, true
	case bytes.HasPrefix(raw, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg", raw, true
	}
	return "", nil, false
}

// ThumbnailPreview is the best thumbnail that decodes, or nil. It never
// fails: a missing preview must not stop the print being recorded.
func ThumbnailPreview(path string) (p *Preview) {
	defer func() {
		if r := recover(); r != nil {
			logx.Errorf("reading the plate thumbnail failed; the print is recorded without it: %v", r)
			p = nil
		}
	}()
	thumbs, err := ReadThumbnails(path)
	if err != nil {
		logx.Errorf("reading the plate thumbnail failed; the print is recorded without it: %v", err)
		return nil
	}
	for _, t := range previewOrder(thumbs) {
		contentType, raw, ok := decodePreview(t.DataB64)
		if !ok {
			logx.Infof("skipping a %dx%d %s thumbnail that does not decode", t.Width, t.Height, t.Kind)
			continue
		}
		return &Preview{ContentType: contentType, DataB64: base64.StdEncoding.EncodeToString(raw), Kind: "thumbnail"}
	}
	return nil
}
