package bambu

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// A job's plate image and filament grams come from its 3MF on the printer,
// as Python 1.6.13's read_preview reads them. A 3MF is a ZIP: when the
// printer takes REST, the end of the file and the one member are read,
// never the whole file.

const (
	previewBlock         = 64 << 10 // each ranged read fetches at least this much
	previewRangeBudget   = 4 << 20  // ranged reads past this many bytes give up
	previewDownloadCap   = 50 << 20 // without REST, a larger 3MF is not downloaded
	previewSpoolMax      = 4 << 20  // a larger download goes to a temporary file
	previewMaxCandidates = 8
	sliceInfoMax         = 1 << 20 // a larger slice_info.config is not read
	maxSlicerFilaments   = 64
	maxFilamentGrams     = 100000
	framesBlock          = 1 << 20   // the G-code is read in larger ranges
	framesBudget         = 64 << 20  // a 3MF whose G-code needs more is not drawn
	framesGcodeMax       = 512 << 20 // a larger plate G-code is not drawn
	framesKeep           = 2         // blocks kept while the G-code is read
)

var (
	pngMagic        = []byte("\x89PNG\r\n\x1a\n")
	plateGcode      = regexp.MustCompile(`(?i)(?:^|/)plate_(\d{1,3})\.gcode$`)
	storagePrefixes = []string{"/sdcard", "/mnt/sdcard", "/media/sdcard"}
)

// errNoFile is fileSource.Size's answer for a file that is not there.
var errNoFile = errors.New("no such file")

// fileSource is the little of the printer's file store the preview code
// needs (tests replace it).
type fileSource interface {
	// Size is the file's length: errNoFile when it is not there, -1 (and
	// nil) when the size is unknown.
	Size(ctx context.Context, path string) (int64, error)
	// SupportsRest is whether the printer takes a restart offset.
	SupportsRest(ctx context.Context) bool
	// ReadRange reads up to length bytes from offset.
	ReadRange(ctx context.Context, path string, offset, length int64) ([]byte, error)
	// ReadAll copies the whole file to w; more than limit bytes is an
	// error.
	ReadAll(ctx context.Context, path string, limit int64, w io.Writer) (int64, error)
	// Names lists a folder's files by base name.
	Names(ctx context.Context, dir string) ([]string, error)
}

// previewError is a preview that could not be read, with the paths looked
// at (Python's PreviewError).
type previewError struct {
	msg   string
	tried []string
	// noFiles is set when /cache and / were listed and held no file: the
	// printer keeps no job files over FTPS, as a P2S or A1 without a USB
	// drive does.
	noFiles bool
}

func (e *previewError) Error() string {
	s := e.msg
	if len(e.tried) > 0 {
		s += " (looked at " + strings.Join(e.tried, ", ") + ")"
	}
	if e.noFiles {
		s += ", and it lists no files in /cache or / (is a USB drive in it?)"
	}
	return s
}

// readPreview finds the job's 3MF through src and reads its plate image
// and grams (Python's read_preview). gcodeFile and subtaskName are the
// printer's gcode_file and subtask_name. paths, when given, are the only
// places looked at (--preview-path).
func readPreview(ctx context.Context, src fileSource, gcodeFile, subtaskName string, paths ...string) (driver.Preview, error) {
	return readPreviewFrames(ctx, src, gcodeFile, subtaskName, false, paths...)
}

// readPreviewFrames is readPreview, and when frames is true the job's
// growth frames too, drawn from the plate's G-code in the 3MF. Frames are
// best effort: a failure is logged and leaves Frames nil.
func readPreviewFrames(ctx context.Context, src fileSource, gcodeFile, subtaskName string, frames bool, paths ...string) (driver.Preview, error) {
	var tried []string
	path, size := "", int64(0)
	found := false
	candidates := paths
	if len(candidates) == 0 {
		candidates = previewCandidates(gcodeFile, subtaskName)
	}
	for _, p := range candidates {
		tried = append(tried, p)
		n, err := src.Size(ctx, p)
		if errors.Is(err, errNoFile) {
			continue
		}
		if err != nil {
			return driver.Preview{}, err
		}
		path, size, found = p, n, true
		break
	}
	noFiles := false
	if !found && len(paths) == 0 {
		p, listed, err := findInListing(ctx, src, subtaskName)
		if err != nil {
			return driver.Preview{}, err
		}
		noFiles = listed == 0
		if p != "" {
			tried = append(tried, p)
			n, err := src.Size(ctx, p)
			switch {
			case err == nil:
				path, size, found = p, n, true
			case !errors.Is(err, errNoFile):
				return driver.Preview{}, err
			}
		}
	}
	if !found {
		return driver.Preview{}, &previewError{msg: "the job's 3MF is not on the printer", tried: tried, noFiles: noFiles}
	}
	if size > 0 && src.SupportsRest(ctx) {
		rr := &rangeReader{ctx: ctx, src: src, path: path, size: size, block: previewBlock, budget: previewRangeBudget}
		got, err := evidence(rr, size, gcodeFile)
		var pe *previewError
		switch {
		case err == nil && rr.err == nil:
			got.Path = path
			if frames {
				// The central directory is read already: only the G-code is fetched.
				fr := &rangeReader{ctx: ctx, src: src, path: path, size: size, block: framesBlock, budget: framesBudget,
					segments: slices.Clone(rr.segments), keep: framesKeep}
				got.Frames, got.GCodeHash = readFrames(fr, size, gcodeFile, path)
			}
			return got, nil
		case errors.As(rr.err, &pe):
			return driver.Preview{}, rr.err // over the budget, or the printer sent nothing
		case rr.err == nil && errors.As(err, &pe):
			return driver.Preview{}, err // no usable image and no grams
		case ctx.Err() != nil:
			return driver.Preview{}, ctx.Err()
		}
		if rr.err != nil {
			err = rr.err
		}
		logx.Infof("ranged read of %s failed (%v); downloading it instead", path, err)
	}
	if size > previewDownloadCap {
		return driver.Preview{}, &previewError{
			msg: fmt.Sprintf("%s is %d bytes, over the %d byte cap", path, size, previewDownloadCap), tried: tried,
		}
	}
	s := &spool{max: previewSpoolMax}
	defer s.close()
	if _, err := src.ReadAll(ctx, path, previewDownloadCap, s); err != nil {
		return driver.Preview{}, err
	}
	ra, n, err := s.readerAt()
	if err != nil {
		return driver.Preview{}, err
	}
	got, err := evidence(ra, n, gcodeFile)
	if pe := (*previewError)(nil); err != nil && !errors.As(err, &pe) {
		return driver.Preview{}, &previewError{msg: fmt.Sprintf("%s is not a 3MF (%v)", path, err), tried: tried}
	}
	if err != nil {
		return driver.Preview{}, err
	}
	got.Path = path
	if frames {
		got.Frames, got.GCodeHash = readFrames(ra, n, gcodeFile, path)
	}
	return got, nil
}

// readFrames draws the job's growth frames from the plate's G-code in an
// open 3MF, and hashes that G-code (gcode.HashFile); nil frames, logged,
// when there is none or it cannot be read or drawn. The hash is kept when
// only the drawing failed.
func readFrames(ra io.ReaderAt, size int64, gcodeFile, path string) (*driver.Frames, string) {
	f, hash, err := plateFrames(ra, size, gcodeFile)
	if err != nil {
		logx.Infof("growth frames of %s not drawn: %v", path, err)
		return nil, hash
	}
	return f, hash
}

func plateFrames(ra io.ReaderAt, size int64, gcodeFile string) (frames *driver.Frames, hash string, err error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, "", err
	}
	plate := plateFromGcodeFile(gcodeFile)
	if plate == 0 {
		plate = plateFromMembers(memberNames(zr))
	}
	if plate == 0 {
		plate = 1
	}
	name := "Metadata/plate_" + strconv.Itoa(plate) + ".gcode"
	m := member(zr, name)
	if m == nil {
		return nil, "", fmt.Errorf("the 3MF has no %s", name)
	}
	if m.UncompressedSize64 > framesGcodeMax {
		return nil, "", fmt.Errorf("%s is %d bytes, over %d", name, m.UncompressedSize64, framesGcodeMax)
	}
	tmp, err := os.CreateTemp("", "layerdeck-frames-*.gcode")
	if err != nil {
		return nil, "", err
	}
	defer func() {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
	}()
	rc, err := m.Open()
	if err != nil {
		return nil, "", err
	}
	_, err = io.Copy(tmp, io.LimitReader(rc, framesGcodeMax))
	_ = rc.Close()
	if err != nil {
		return nil, "", err
	}
	if err := tmp.Sync(); err != nil {
		return nil, "", err
	}
	if hash, err = gcode.HashFile(tmp.Name()); err != nil {
		return nil, "", err
	}
	info, err := gcode.Parse(tmp.Name())
	if err != nil {
		return nil, hash, err
	}
	g := gcode.FramesFromFile(tmp.Name(), info)
	if g == nil {
		return nil, hash, errors.New("too little to draw, or no layer marks")
	}
	return &driver.Frames{PNG: g.PNG, Size: g.Size, Layers: g.Layers, TotalLayers: g.TotalLayers}, hash, nil
}

// evidence is the plate image and grams of an open 3MF (Python's
// plate_evidence): grams without an image still count.
func evidence(ra io.ReaderAt, size int64, gcodeFile string) (driver.Preview, error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return driver.Preview{}, err
	}
	grams := plateGrams(zr, gcodeFile)
	member, png, err := extractPreview(zr, gcodeFile)
	if pe := (*previewError)(nil); err != nil && (!errors.As(err, &pe) || len(grams) == 0) {
		return driver.Preview{}, err
	}
	return driver.Preview{PNG: png, FilamentG: grams, Member: member}, nil
}

// plateFromGcodeFile is the plate a job runs, from the printer's
// gcode_file ("/data/Metadata/plate_2.gcode"); 0 when it does not say.
func plateFromGcodeFile(gcodeFile string) int {
	m := plateGcode.FindStringSubmatch(pyfmt.Strip(gcodeFile))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// plateFromMembers is the plate of a 3MF sliced for one plate, which
// holds that plate's G-code only; 0 when it holds none or several.
func plateFromMembers(names []string) int {
	plates := map[int]bool{}
	for _, name := range names {
		if !strings.HasPrefix(name, "Metadata/") {
			continue
		}
		if m := plateGcode.FindStringSubmatch(name); m != nil {
			n, _ := strconv.Atoi(m[1])
			plates[n] = true
		}
	}
	if len(plates) != 1 {
		return 0
	}
	for n := range plates {
		return n
	}
	return 0
}

// safeName is a path that cannot inject an FTP command or leave the
// storage.
func safeName(name string) bool {
	return name != "" && !strings.ContainsAny(name, "\r\n\x00") && !slices.Contains(strings.Split(name, "/"), "..")
}

// storagePath is a path the printer reports on its storage card, as its
// FTPS server shows it.
func storagePath(path string) string {
	for _, prefix := range storagePrefixes {
		if strings.HasPrefix(path, prefix+"/") {
			return path[len(prefix):]
		}
	}
	return path
}

func has3MFSuffix(name string) bool { return strings.HasSuffix(strings.ToLower(name), ".3mf") }

// previewCandidates is where the job's 3MF may be on the printer, most
// likely first, at most previewMaxCandidates: the gcode_file itself when
// it names a 3MF, then the job's name in /cache (where a job sent from
// Studio lands) and at the top of the storage, as .gcode.3mf and .3mf.
func previewCandidates(gcodeFile, subtaskName string) []string {
	var out []string
	add := func(path string) {
		if safeName(path) && !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	gfile := pyfmt.Strip(gcodeFile)
	if strings.Contains(gfile, "://") { // a cloud job's URL: only its file name means anything here
		gfile, _, _ = strings.Cut(gfile, "?")
		gfile = gfile[strings.LastIndex(gfile, "/")+1:]
	}
	if has3MFSuffix(gfile) {
		if strings.HasPrefix(gfile, "/") {
			add(storagePath(gfile))
		} else {
			add("/cache/" + gfile)
			add("/" + gfile)
		}
	}
	raw := pyfmt.Strip(subtaskName)
	names := []string{html.UnescapeString(raw)}
	if raw != names[0] {
		names = append(names, raw)
	}
	for _, name := range names {
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		files := []string{name + ".gcode.3mf", name + ".3mf"}
		if has3MFSuffix(name) {
			files = []string{name}
		}
		for _, f := range files {
			add("/cache/" + f)
			add("/" + f)
		}
	}
	return out[:min(len(out), previewMaxCandidates)]
}

// base3MF is a file's base name in lower case, without .gcode.3mf or .3mf.
func base3MF(name string) string {
	name = strings.ToLower(name[strings.LastIndex(name, "/")+1:])
	for _, ext := range []string{".gcode.3mf", ".3mf"} {
		if strings.HasSuffix(name, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// findInListing is the 3MF in /cache or / whose name is the job's, when no
// candidate path was there; "" for none. listed is how many names the two
// folders held, -1 when they were not listed (the job has no name).
func findInListing(ctx context.Context, src fileSource, subtaskName string) (path string, listed int, err error) {
	want := map[string]bool{base3MF(html.UnescapeString(subtaskName)): true, base3MF(subtaskName): true}
	delete(want, "")
	if len(want) == 0 {
		return "", -1, nil
	}
	for _, folder := range []string{"/cache", "/"} {
		names, nerr := src.Names(ctx, folder)
		if nerr != nil {
			return "", 0, nerr
		}
		listed += len(names)
		for _, name := range names {
			if has3MFSuffix(name) && want[base3MF(name)] && safeName(name) {
				return strings.TrimRight(folder, "/") + "/" + name, listed, nil
			}
		}
	}
	return "", listed, nil
}

func previewMembers(plate int) []string {
	n := strconv.Itoa(plate)
	return []string{"Metadata/plate_" + n + ".png", "Metadata/plate_" + n + "_small.png", "Metadata/top_" + n + ".png"}
}

func validPreview(data []byte) bool {
	return len(data) > 0 && len(data) <= gcode.MaxPreviewBytes && bytes.HasPrefix(data, pngMagic)
}

// member is the 3MF's member of that name; the last one, as Python's
// getinfo, when it is there twice.
func member(zr *zip.Reader, name string) *zip.File {
	for i := len(zr.File) - 1; i >= 0; i-- {
		if zr.File[i].Name == name {
			return zr.File[i]
		}
	}
	return nil
}

func memberNames(zr *zip.Reader) []string {
	names := make([]string, len(zr.File))
	for i, f := range zr.File {
		names[i] = f.Name
	}
	return names
}

// readMember reads a member of at most limit bytes.
func readMember(f *zip.File, limit int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is over %d bytes", f.Name, limit)
	}
	return data, nil
}

// extractPreview is the job's plate image in an open 3MF: plate_<N>.png,
// else the small one, else the top view, the first that is a PNG of at
// most gcode.MaxPreviewBytes. A member over the cap is skipped unread.
func extractPreview(zr *zip.Reader, gcodeFile string) (string, []byte, error) {
	plate := plateFromGcodeFile(gcodeFile)
	if plate == 0 {
		plate = plateFromMembers(memberNames(zr))
	}
	if plate == 0 {
		plate = 1
	}
	for _, name := range previewMembers(plate) {
		f := member(zr, name)
		if f == nil {
			continue
		}
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > gcode.MaxPreviewBytes {
			logx.Infof("skipping %s: %d bytes", name, f.UncompressedSize64)
			continue
		}
		data, err := readMember(f, gcode.MaxPreviewBytes)
		if err != nil {
			return "", nil, err
		}
		if validPreview(data) {
			return name, data, nil
		}
	}
	return "", nil, &previewError{msg: fmt.Sprintf("the 3MF has no usable image of plate %d", plate)}
}

// plateGrams is the grams of each filament of the job's plate, from
// Bambu Studio's slice_info.config (one-based plate and filament ids). A
// member that is missing, too big or malformed gives none: it costs no
// image.
func plateGrams(zr *zip.Reader, gcodeFile string) []float64 {
	f := member(zr, "Metadata/slice_info.config")
	if f == nil || f.UncompressedSize64 > sliceInfoMax {
		return nil
	}
	raw, err := readMember(f, sliceInfoMax)
	if err != nil || bytes.Contains(raw, []byte("<!DOCTYPE")) || bytes.Contains(raw, []byte("<!ENTITY")) ||
		bytes.IndexByte(raw, 0) >= 0 {
		return nil
	}
	root, err := parseXML(raw)
	if err != nil {
		return nil
	}
	index := plateFromGcodeFile(gcodeFile)
	if index == 0 {
		index = plateFromMembers(memberNames(zr))
	}
	plates := root.children("plate")
	for _, plate := range plates {
		ident := plate.indexMetadata()
		if ident == nil || index == 0 {
			if len(plates) != 1 {
				continue
			}
		} else {
			value, ok := ident.attr("value")
			if !ok {
				return nil
			}
			n, ok := pyInt(value)
			if !ok {
				return nil
			}
			if n != index {
				continue
			}
		}
		return filamentGrams(plate)
	}
	return nil
}

// filamentGrams is a plate's grams by filament id; nil when an id or a
// weight is missing, out of range or repeated, or every weight is 0.
func filamentGrams(plate *xmlElem) []float64 {
	var grams []float64
	seen := map[int]bool{}
	for _, fil := range plate.children("filament") {
		id, ok := fil.attr("id")
		if !ok {
			return nil
		}
		slot, ok := pyInt(id)
		if !ok {
			return nil
		}
		usedG, ok := fil.attr("used_g")
		if !ok {
			return nil
		}
		used, err := pyfmt.ParseFloat(usedG)
		if err != nil {
			return nil
		}
		if slot < 1 || slot > maxSlicerFilaments || !(used >= 0 && used <= maxFilamentGrams) {
			return nil
		}
		for len(grams) < slot {
			grams = append(grams, 0)
		}
		if seen[slot] {
			return nil
		}
		seen[slot] = true
		grams[slot-1] = used
	}
	for _, g := range grams {
		if g != 0 {
			return grams
		}
	}
	return nil
}

// xmlElem is an XML element with its attributes and child elements.
type xmlElem struct {
	XMLName  xml.Name
	Attrs    []xml.Attr `xml:",any,attr"`
	Children []xmlElem  `xml:",any"`
}

// children are the child elements of that name, with no namespace, as
// ElementTree's findall(name).
func (e *xmlElem) children(name string) []*xmlElem {
	var out []*xmlElem
	for i := range e.Children {
		if c := &e.Children[i]; c.XMLName.Space == "" && c.XMLName.Local == name {
			out = append(out, c)
		}
	}
	return out
}

func (e *xmlElem) attr(name string) (string, bool) {
	for _, a := range e.Attrs {
		if a.Name.Space == "" && a.Name.Local == name {
			return a.Value, true
		}
	}
	return "", false
}

// indexMetadata is the plate's first <metadata key="index">, nil for none.
func (e *xmlElem) indexMetadata() *xmlElem {
	for _, m := range e.children("metadata") {
		if key, ok := m.attr("key"); ok && key == "index" {
			return m
		}
	}
	return nil
}

// parseXML reads a whole XML document: one element, with nothing but
// white space, comments and processing instructions around it, and no
// element that repeats an attribute, as ElementTree requires. A UTF-8 byte
// order mark at the start is skipped, as ElementTree skips it.
func parseXML(raw []byte) (*xmlElem, error) {
	raw = bytes.TrimPrefix(raw, []byte("\ufeff"))
	d := xml.NewDecoder(bytes.NewReader(raw))
	var root *xmlElem
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if root != nil {
				return nil, errors.New("junk after the document element")
			}
			root = &xmlElem{}
			if err := d.DecodeElement(root, &t); err != nil {
				return nil, err
			}
		case xml.CharData:
			if len(bytes.Trim(t, " \t\r\n")) != 0 {
				return nil, errors.New("text outside the document element")
			}
		case xml.Directive:
			return nil, errors.New("a declaration in the document")
		}
	}
	if root == nil {
		return nil, errors.New("no element")
	}
	if err := root.uniqueAttrs(); err != nil {
		return nil, err
	}
	return root, nil
}

// uniqueAttrs refuses an element, here or below, that gives one attribute
// twice: expat does, so Python reads nothing from such a document. Names
// are compared with their namespace resolved, as expat compares them.
func (e *xmlElem) uniqueAttrs() error {
	for i, a := range e.Attrs {
		for _, b := range e.Attrs[:i] {
			if a.Name == b.Name {
				return fmt.Errorf("element <%s> repeats the attribute %s", e.XMLName.Local, a.Name.Local)
			}
		}
	}
	for i := range e.Children {
		if err := e.Children[i].uniqueAttrs(); err != nil {
			return err
		}
	}
	return nil
}

// rangeReader is a remote file as an io.ReaderAt made of ranged reads, for
// archive/zip (Python's RangeFile): it reads the end of the central
// directory, the central directory and one member, each fetched once.
// Reads past budget bytes in all fail with a previewError.
type rangeReader struct {
	ctx           context.Context
	src           fileSource
	path          string
	size          int64
	block, budget int64
	fetched       int64
	segments      []segment
	// keep, when above 0, is how many of the latest segments are kept: a
	// member read once from start to end needs no more.
	keep int
	// err is the first failure; every later read returns it.
	err error
}

type segment struct {
	start int64
	data  []byte
}

func (r *rangeReader) cached(off int64) []byte {
	for _, s := range r.segments {
		if s.start <= off && off < s.start+int64(len(s.data)) {
			return s.data[off-s.start:]
		}
	}
	return nil
}

// fetch reads from off, at least one block. A read in the last block takes
// the whole last block, so the end of the central directory, the ZIP64
// locator and (in a 3MF) the central directory come in one transfer.
func (r *rangeReader) fetch(off, n int64) ([]byte, error) {
	start := off
	if off+n > r.size-r.block {
		start = min(off, max(0, r.size-r.block))
	}
	length := min(max(n+off-start, r.block), r.size-start)
	if r.fetched+length > r.budget {
		return nil, &previewError{msg: fmt.Sprintf("reading %s needs more than %d bytes. Giving up", r.path, r.budget)}
	}
	// A read that ends at the end of the file asks for one byte more, so
	// the transfer runs to its end and the FTPS session stays usable.
	ask := length
	if start+length >= r.size {
		ask = length + 1
	}
	data, err := r.src.ReadRange(r.ctx, r.path, start, ask)
	if err != nil {
		return nil, err
	}
	data = data[:min(int64(len(data)), length)]
	if int64(len(data)) <= off-start {
		return nil, &previewError{msg: fmt.Sprintf("the printer sent nothing for %s at offset %d", r.path, off)}
	}
	r.fetched += int64(len(data))
	r.segments = append(r.segments, segment{start: start, data: data})
	if r.keep > 0 && len(r.segments) > r.keep {
		r.segments = slices.Delete(r.segments, 0, len(r.segments)-r.keep)
	}
	return data[off-start:], nil
}

func (r *rangeReader) ReadAt(p []byte, off int64) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	want := min(int64(len(p)), max(0, r.size-off))
	n := int64(0)
	for n < want {
		chunk := r.cached(off + n)
		if chunk == nil {
			var err error
			if chunk, err = r.fetch(off+n, want-n); err != nil {
				r.err = err
				return int(n), err
			}
		}
		n += int64(copy(p[n:want], chunk))
	}
	if n < int64(len(p)) {
		return int(n), io.EOF
	}
	return int(n), nil
}

// spool keeps a download in memory up to max bytes, then in a temporary
// file, which close removes (Python's SpooledTemporaryFile).
type spool struct {
	max  int
	buf  bytes.Buffer
	file *os.File
}

func (s *spool) Write(p []byte) (int, error) {
	if s.file == nil && s.buf.Len()+len(p) > s.max {
		f, err := os.CreateTemp("", "layerdeck-preview-*.3mf")
		if err != nil {
			return 0, err
		}
		s.file = f
		if _, err := f.Write(s.buf.Bytes()); err != nil {
			return 0, err
		}
		s.buf = bytes.Buffer{}
	}
	if s.file != nil {
		return s.file.Write(p)
	}
	return s.buf.Write(p)
}

func (s *spool) readerAt() (io.ReaderAt, int64, error) {
	if s.file == nil {
		return bytes.NewReader(s.buf.Bytes()), int64(s.buf.Len()), nil
	}
	info, err := s.file.Stat()
	if err != nil {
		return nil, 0, err
	}
	return s.file, info.Size(), nil
}

func (s *spool) close() {
	if s.file != nil {
		_ = s.file.Close()
		_ = os.Remove(s.file.Name())
	}
}
