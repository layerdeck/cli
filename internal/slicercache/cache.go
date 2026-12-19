// Package slicercache reads a job's plate preview and filament grams from
// Bambu Studio's or OrcaSlicer's local session temp folder when the printer's
// FTPS store has no 3MF for the job (for example a P2S with no USB drive).
//
// While a slicer session is open, slicing a plate writes the complete G-code
// to <temp>/(bamboo_model|orcaslicer_model)/<day>/<HH_MM_SS>#<pid>#<id>/
// Metadata/.<pid>.<plate0>.gcode, beside origin.txt, plate_<N>.json and any
// plate_<N>.png thumbnails. Everything here is read-only and never follows
// symlinks.
package slicercache

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// ErrNotFound is returned when no local slicer session holds a matching slice.
var ErrNotFound = errors.New("no matching slice in the local slicer cache")

const (
	// maxMatchAge bounds how old a name-matched slice may be.
	maxMatchAge = 24 * time.Hour
	// maxFallbackAge bounds how old an unnamed single-candidate slice may be.
	maxFallbackAge = 5 * time.Minute
	// maxFutureSkew tolerates slight clock drift on file timestamps.
	maxFutureSkew = 5 * time.Minute
	// freshPNGGrace allows a plate PNG written right before its G-code to
	// count as belonging to that slice.
	freshPNGGrace = 5 * time.Second

	// Bounds on filesystem traversal and reads so a crowded temp folder
	// never stalls or allocates unbounded memory.
	maxDayDirs     = 64
	maxSessionDirs = 256
	maxMetaEntries = 256
	maxOriginBytes = 4 * 1024
	maxJSONBytes   = 1 << 20
	headerScanMax  = 64 * 1024

	maxSlicerFilaments = 64
	maxFilamentGrams   = 100000
)

var (
	pngMagic      = []byte("\x89PNG\r\n\x1a\n")
	plateGcodeRE  = regexp.MustCompile(`(?i)(?:^|/)plate_(\d{1,3})\.gcode$`)
	tempGcodeRE   = regexp.MustCompile(`^\.(\d+)\.(\d{1,3})\.gcode$`)
	sessionDirRE  = regexp.MustCompile(`^\d+_\d+_\d+#\d+#\d+$`)
	plateSuffixRE = regexp.MustCompile(`(?i)(?:[\s_-]+)plate[\s_-]+(\d{1,3})$`)
	separatorsRE  = regexp.MustCompile(`[\s_-]+`)
	modelExts     = []string{".gcode.3mf", ".3mf", ".gcode", ".stl", ".step", ".stp", ".obj", ".amf"}
)

// Store scans local slicer temp folders for a job's slice.
type Store struct {
	// Roots are the slicer temp roots (bamboo_model, orcaslicer_model, ...).
	// When nil, DefaultRoots is used on each lookup.
	Roots []string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

// Default is a Store using the OS's default slicer temp roots.
func Default() *Store { return &Store{} }

// DefaultRoots returns the Bambu Studio and OrcaSlicer temp folders for the
// current OS.
func DefaultRoots() []string {
	return rootsFor(runtime.GOOS, os.TempDir(), os.Getenv)
}

func rootsFor(goos, tempDir string, getenv func(string) string) []string {
	var roots []string
	add := func(p string) {
		if p != "" && !slices.Contains(roots, p) {
			roots = append(roots, p)
		}
	}
	if tempDir != "" {
		add(filepath.Join(tempDir, "bamboo_model"))
		add(filepath.Join(tempDir, "orcaslicer_model"))
	}
	if goos == "linux" {
		if run := getenv("XDG_RUNTIME_DIR"); run != "" {
			add(filepath.Join(run, ".flatpak", "com.bambulab.BambuStudio", "tmp", "bamboo_model"))
			add(filepath.Join(run, ".flatpak", "io.github.softfever.OrcaSlicer", "tmp", "orcaslicer_model"))
		}
	}
	return roots
}

type candidate struct {
	sessionDir string
	metaDir    string
	gcodePath  string
	plate      int // 1-based
	modTime    time.Time
}

// Preview finds the slice for job in the local slicer cache and returns its
// preview image and filament grams. Match says how it was found: by name with
// the printer's layer count (MatchLayers), by name alone (MatchName), or as
// the one recent slice (MatchRecent).
func (s *Store) Preview(ctx context.Context, job driver.Job) (driver.Preview, error) {
	if err := ctx.Err(); err != nil {
		return driver.Preview{}, err
	}
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	roots := s.Roots
	if roots == nil {
		roots = DefaultRoots()
	}
	targetPlate := plateFromGcodeFile(job.File)
	cands := collectCandidates(roots, targetPlate, now)
	if len(cands) == 0 {
		return driver.Preview{}, ErrNotFound
	}
	wantNames := jobWantNames(job.Name)
	wantLayers := 0
	if job.TotalLayers != nil && *job.TotalLayers > 0 {
		wantLayers = *job.TotalLayers
	}

	var matched *candidate
	var fallback *candidate
	fallbackCount := 0
	match := driver.MatchRecent

	for i := range cands {
		if err := ctx.Err(); err != nil {
			return driver.Preview{}, err
		}
		c := &cands[i]
		if len(wantNames) > 0 && candidateMatchesNames(*c, wantNames) {
			match = driver.MatchName
			if wantLayers > 0 {
				gotLayers := gcodeTotalLayers(c.gcodePath)
				if gotLayers > 0 && gotLayers != wantLayers {
					continue
				}
				if gotLayers == wantLayers {
					match = driver.MatchLayers
				}
			}
			matched = c
			break
		}
		if now.Sub(c.modTime) <= maxFallbackAge {
			if wantLayers > 0 {
				if gotLayers := gcodeTotalLayers(c.gcodePath); gotLayers > 0 && gotLayers != wantLayers {
					continue
				}
			}
			fallbackCount++
			if fallbackCount == 1 {
				fallback = c
			}
		}
	}
	if matched == nil {
		if fallbackCount == 1 && fallback != nil {
			matched = fallback
		} else {
			return driver.Preview{}, ErrNotFound
		}
	}
	got, err := extractFromCandidate(*matched)
	if err != nil {
		return driver.Preview{}, err
	}
	got.Match = match
	return got, nil
}

func collectCandidates(roots []string, targetPlate int, now time.Time) []candidate {
	var out []candidate
	for _, root := range roots {
		dayEntries, err := readDirBounded(root, maxDayDirs)
		if err != nil {
			continue
		}
		for _, day := range dayEntries {
			if !day.IsDir() || day.Type()&os.ModeSymlink != 0 {
				continue
			}
			dayPath := filepath.Join(root, day.Name())
			sessEntries, err := readDirBounded(dayPath, maxSessionDirs)
			if err != nil {
				continue
			}
			for _, sess := range sessEntries {
				if !sess.IsDir() || sess.Type()&os.ModeSymlink != 0 || !sessionDirRE.MatchString(sess.Name()) {
					continue
				}
				sessPath := filepath.Join(dayPath, sess.Name())
				metaPath := filepath.Join(sessPath, "Metadata")
				if !isRealDir(metaPath) {
					continue
				}
				metaEntries, err := readDirBounded(metaPath, maxMetaEntries)
				if err != nil {
					continue
				}
				for _, f := range metaEntries {
					if f.IsDir() || f.Type()&os.ModeSymlink != 0 {
						continue
					}
					m := tempGcodeRE.FindStringSubmatch(f.Name())
					if m == nil {
						continue
					}
					plate0, err := strconv.Atoi(m[2])
					if err != nil {
						continue
					}
					plate := plate0 + 1
					if targetPlate > 0 && plate != targetPlate {
						continue
					}
					gpath := filepath.Join(metaPath, f.Name())
					st, err := os.Lstat(gpath)
					if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
						continue
					}
					mt := st.ModTime()
					age := now.Sub(mt)
					if age > maxMatchAge || age < -maxFutureSkew {
						continue
					}
					out = append(out, candidate{
						sessionDir: sessPath,
						metaDir:    metaPath,
						gcodePath:  gpath,
						plate:      plate,
						modTime:    mt,
					})
				}
			}
		}
	}
	// Newest slice first so the first match wins.
	slices.SortFunc(out, func(a, b candidate) int {
		if a.modTime.After(b.modTime) {
			return -1
		}
		if a.modTime.Before(b.modTime) {
			return 1
		}
		return strings.Compare(a.gcodePath, b.gcodePath)
	})
	return out
}

func readDirBounded(dir string, limit int) ([]os.DirEntry, error) {
	f, err := os.Open(dir) //nolint:gosec // G304: OS temp slicer directory checked by caller
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(limit)
	if errors.Is(err, io.EOF) {
		return entries, nil
	}
	return entries, err
}

func isRealDir(path string) bool {
	st, err := os.Lstat(path)
	return err == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0
}

func plateFromGcodeFile(gcodeFile string) int {
	m := plateGcodeRE.FindStringSubmatch(pyfmt.Strip(gcodeFile))
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

func jobWantNames(subtaskName string) map[string]bool {
	raw := pyfmt.Strip(subtaskName)
	if raw == "" {
		return nil
	}
	want := map[string]bool{}
	add := func(s string) {
		if n := normaliseName(s); n != "" {
			want[n] = true
		}
	}
	add(raw)
	if stripped := plateSuffixRE.ReplaceAllString(normaliseName(raw), ""); stripped != "" {
		want[stripped] = true
	}
	return want
}

func normaliseName(s string) string {
	s = strings.ToLower(pyfmt.Strip(html.UnescapeString(s)))
	if i := strings.LastIndexAny(s, `/\`); i >= 0 {
		s = s[i+1:]
	}
	for _, ext := range modelExts {
		if len(s) > len(ext) && strings.HasSuffix(s, ext) {
			s = s[:len(s)-len(ext)]
			break
		}
	}
	return strings.TrimSpace(separatorsRE.ReplaceAllString(s, " "))
}

func candidateMatchesNames(c candidate, want map[string]bool) bool {
	if origin := readOriginName(c.sessionDir); origin != "" && want[normaliseName(origin)] {
		return true
	}
	objs := readPlateJSONObjects(c.metaDir, c.plate)
	for _, name := range objs {
		if want[normaliseName(name)] {
			return true
		}
	}
	if len(objs) > 0 {
		return false
	}
	project, _ := printhook.SliceNames(c.gcodePath)
	return project != "" && want[normaliseName(project)]
}

func readOriginName(sessionDir string) string {
	raw, ok := readRegularCapped(filepath.Join(sessionDir, "origin.txt"), maxOriginBytes)
	if !ok || len(raw) == 0 {
		return ""
	}
	lines := pyfmt.SplitLines(pyfmt.Strip(pyfmt.Decode(raw)))
	if len(lines) == 0 {
		return ""
	}
	return pyfmt.Strip(lines[0])
}

type plateJSON struct {
	BBoxObjects []struct {
		Name string `json:"name"`
	} `json:"bbox_objects"`
}

func readPlateJSONObjects(metaDir string, plate int) []string {
	path := filepath.Join(metaDir, "plate_"+strconv.Itoa(plate)+".json")
	raw, ok := readRegularCapped(path, maxJSONBytes)
	if !ok {
		return nil
	}
	var doc plateJSON
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	names := make([]string, 0, len(doc.BBoxObjects))
	for _, o := range doc.BBoxObjects {
		if o.Name != "" {
			names = append(names, o.Name)
		}
	}
	return names
}

// gcodeTotalLayers reads "; total layer number: N" from the G-code header;
// 0 when absent or unreadable. Reads a small 4 KiB chunk first (where Bambu
// Studio writes the header) and only reads up to headerScanMax if needed.
func gcodeTotalLayers(path string) int {
	f, err := os.Open(path) //nolint:gosec // G304: verified regular G-code file in temp session
	if err != nil {
		return 0
	}
	defer func() { _ = f.Close() }()
	var small [4096]byte
	n, err := io.ReadFull(f, small[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0
	}
	if layers, done := scanTotalLayers(small[:n]); done {
		return layers
	}
	if n < len(small) {
		return 0
	}
	rest := make([]byte, headerScanMax-len(small))
	m, err := io.ReadFull(f, rest)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return 0
	}
	layers, _ := scanTotalLayers(rest[:m])
	return layers
}

func scanTotalLayers(buf []byte) (layers int, done bool) {
	for len(buf) > 0 {
		line, rest, _ := bytes.Cut(buf, []byte{'\n'})
		buf = rest
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != ';' { //tui-text:allow G-code comment marker
			continue
		}
		body := bytes.TrimSpace(line[1:])
		if bytes.Equal(body, []byte("HEADER_BLOCK_END")) {
			return 0, true
		}
		const prefix = "total layer number"
		if len(body) > len(prefix) && strings.EqualFold(string(body[:len(prefix)]), prefix) {
			val := bytes.TrimSpace(bytes.TrimLeft(body[len(prefix):], " \t:="))
			if n, err := strconv.Atoi(string(val)); err == nil && n > 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func extractFromCandidate(c candidate) (driver.Preview, error) {
	info, err := gcode.Parse(c.gcodePath)
	if err != nil {
		return driver.Preview{}, err
	}
	grams := cleanGrams(info.FilamentUsedG)
	hash, err := gcode.HashFile(c.gcodePath)
	if err != nil {
		return driver.Preview{}, err
	}
	png, ct, kind, member := extractPreviewImage(c, info)
	if len(png) == 0 && len(grams) == 0 {
		return driver.Preview{}, ErrNotFound
	}
	return driver.Preview{
		PNG:         png,
		ContentType: ct,
		Kind:        kind,
		FilamentG:   grams,
		Path:        c.gcodePath,
		Member:      member,
		Frames:      driverFrames(gcode.FramesFromFile(c.gcodePath, info)),
		GCodeHash:   hash,
	}, nil
}

func driverFrames(f *gcode.Frames) *driver.Frames {
	if f == nil {
		return nil
	}
	return &driver.Frames{PNG: f.PNG, Size: f.Size, Layers: f.Layers, TotalLayers: f.TotalLayers}
}

func cleanGrams(in []float64) []float64 {
	if len(in) == 0 || len(in) > maxSlicerFilaments {
		return nil
	}
	out := make([]float64, len(in))
	positive := false
	for i, g := range in {
		if !(g >= 0 && g <= maxFilamentGrams) {
			return nil
		}
		if g > 0 {
			positive = true
		}
		out[i] = g
	}
	if !positive {
		return nil
	}
	return out
}

// extractPreviewImage picks the most accurate preview image for candidate c:
//  1. A fresh plate_<N>.png written at/after the G-code slice (kind "plate").
//  2. An embedded G-code thumbnail (kind "thumbnail").
//  3. A toolpath render drawn from the sliced G-code itself (kind "rendered").
//  4. Any valid plate_<N>.png in Metadata (kind "plate"), e.g. if the toolpath
//     was too small to draw.
func extractPreviewImage(c candidate, info gcode.Info) (data []byte, contentType, kind, member string) {
	plateData, plateMember, plateFresh := readPlatePNG(c.metaDir, c.plate, c.modTime)
	if len(plateData) > 0 && plateFresh {
		return plateData, "image/png", "plate", plateMember
	}
	if thumb := gcode.ThumbnailPreview(c.gcodePath); thumb != nil {
		if raw, err := base64.StdEncoding.DecodeString(thumb.DataB64); err == nil && len(raw) > 0 && len(raw) <= gcode.MaxPreviewBytes {
			return raw, thumb.ContentType, thumb.Kind, "thumbnail"
		}
	}
	if rendered := gcode.RenderedPreview(c.gcodePath, info, "iso"); rendered != nil {
		if raw, err := base64.StdEncoding.DecodeString(rendered.DataB64); err == nil && len(raw) > 0 && len(raw) <= gcode.MaxPreviewBytes {
			return raw, rendered.ContentType, rendered.Kind, "toolpath"
		}
	}
	if len(plateData) > 0 {
		return plateData, "image/png", "plate", plateMember
	}
	return nil, "", "", ""
}

func readPlatePNG(metaDir string, plate int, gcodeMod time.Time) (data []byte, member string, fresh bool) {
	n := strconv.Itoa(plate)
	for _, name := range []string{"plate_" + n + ".png", "plate_" + n + "_small.png", "top_" + n + ".png"} {
		path := filepath.Join(metaDir, name)
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > gcode.MaxPreviewBytes {
			continue
		}
		raw, ok := readRegularCapped(path, gcode.MaxPreviewBytes)
		if !ok || !bytes.HasPrefix(raw, pngMagic) {
			continue
		}
		return raw, "Metadata/" + name, !st.ModTime().Before(gcodeMod.Add(-freshPNGGrace))
	}
	return nil, "", false
}

func readRegularCapped(path string, limit int64) ([]byte, bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() < 0 || st.Size() > limit {
		return nil, false
	}
	f, err := os.Open(path) //nolint:gosec // G304: verified regular non-symlink file in temp session
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	// Pre-size to the file's length (+1 to detect growth past limit) to avoid
	// io.ReadAll's repeated slice growth on small metadata files.
	buf := make([]byte, st.Size()+1)
	n, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false
	}
	if int64(n) > limit {
		return nil, false
	}
	return buf[:n], true
}
