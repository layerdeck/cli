package bambu

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"maps"
	"time"

	"github.com/layerdeck/cli/internal/printer/driver"
)

// What `layerdeck ams --preview-test` reads, and says, of a job's plate
// preview (Python 1.6.13's preview_test): the same reading as the daemon's,
// with where it was found and how.

// PreviewTest is a preview read for a person: the preview, the size of the
// 3MF, and whether it was read by ranged reads (REST) or downloaded whole.
type PreviewTest struct {
	driver.Preview
	Size   int64
	Ranged bool
}

// JobFields is the job's fields as the printer last reported them, by
// their names in the report (gcode_state, task_id, subtask_name,
// gcode_file, ...).
func (s *State) JobFields() map[string]any { return maps.Clone(s.job) }

// TestPreview reads the plate preview of the job with gcodeFile and
// subtaskName over FTPS, within 60 s; paths, when given, are the only
// files looked at. A failure to find the 3MF or an image in it is a
// PreviewMiss.
func (d *Driver) TestPreview(ctx context.Context, p driver.Printer, gcodeFile, subtaskName string, paths ...string) (PreviewTest, error) {
	deadline := time.Now().Add(previewTotal)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	src := &watchedSource{fileSource: &ftpsSource{d: d, p: p, deadline: deadline}, sizes: map[string]int64{}}
	defer src.fileSource.(*ftpsSource).Close()
	got, err := readPreview(ctx, src, gcodeFile, subtaskName, paths...)
	if err != nil {
		return PreviewTest{}, err
	}
	return PreviewTest{Preview: got, Size: src.sizes[got.Path], Ranged: !src.whole}, nil
}

// PreviewMiss is a preview that the printer answered for but that holds
// nothing to use (Python's PreviewError): why, and the files looked at.
// ok is false for any other error.
func PreviewMiss(err error) (why string, tried []string, ok bool) {
	var pe *previewError
	if !errors.As(err, &pe) {
		return "", nil, false
	}
	return pe.msg, pe.tried, true
}

// Folders lists the files of each folder on the printer, for a person
// looking for a job's 3MF; a folder that cannot be listed has none.
func (d *Driver) Folders(ctx context.Context, p driver.Printer, dirs ...string) map[string][]string {
	deadline := time.Now().Add(previewTotal)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	src := &ftpsSource{d: d, p: p, deadline: deadline}
	defer src.Close()
	out := map[string][]string{}
	for _, dir := range dirs {
		names, _ := src.Names(ctx, dir)
		out[dir] = names
	}
	return out
}

// PNGSize is a PNG's width and height from its header (Python's png_size).
func PNGSize(data []byte) (width, height int, ok bool) {
	if len(data) < 24 || string(data[:8]) != string(pngMagic) || string(data[12:16]) != "IHDR" {
		return 0, 0, false
	}
	return int(binary.BigEndian.Uint32(data[16:20])), int(binary.BigEndian.Uint32(data[20:24])), true
}

// watchedSource notes each file's size and whether a whole file was read.
type watchedSource struct {
	fileSource
	sizes map[string]int64
	whole bool
}

func (s *watchedSource) Size(ctx context.Context, path string) (int64, error) {
	n, err := s.fileSource.Size(ctx, path)
	if err == nil {
		s.sizes[path] = n
	}
	return n, err
}

func (s *watchedSource) ReadAll(ctx context.Context, path string, limit int64, w io.Writer) (int64, error) {
	s.whole = true
	return s.fileSource.ReadAll(ctx, path, limit, w)
}
