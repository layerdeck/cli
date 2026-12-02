// Package printhook is the slicer hook: it turns a G-code file into the
// print the API records, saves it in the outbox and sends it
// (layerdeck_print.py's main and submit).
package printhook

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/layerdeck/cli/internal/pyfmt"
)

const (
	nameReadCap     = 4 * 1024          // origin.txt holds one path
	configReadCap   = 2 * 1024 * 1024   // model_settings.config: names, no meshes
	autosaveSizeCap = 512 * 1024 * 1024 // only the zip's directory and one member are read
	labelScanBytes  = 8 * 1024 * 1024   // object labels sit before the first layer
)

// Python's bytes patterns (the object labels): \d is [0-9], \s is
// [ \t\n\r\f\v]; RE2's \s has no \v. Its str patterns (the file and folder
// names): \d is any Unicode decimal digit, \p{Nd}. In both, $ also matches
// before a final "\n", which \n?$ copies.
const ws = `[\t\n\v\f\r ]`

var (
	plateRE          = regexp.MustCompile(`(?i)^(.*?)_?plate_(\p{Nd}+)\n?$`)              // _PLATE_RE
	tempStemRE       = regexp.MustCompile(`^\.?\p{Nd}+\.\p{Nd}+\n?$`)                     // _TEMP_STEM_RE
	bambuTempDirRE   = regexp.MustCompile(`^\p{Nd}+_\p{Nd}+_\p{Nd}+#\p{Nd}+#\p{Nd}+\n?$`) // _BAMBU_TEMP_DIR_RE
	bambuTempGCodeRE = regexp.MustCompile(`^\.\p{Nd}+\.(\p{Nd}+)\n?$`)                    // _BAMBU_TEMP_GCODE_RE
	objectLabelREs   = []*regexp.Regexp{
		regexp.MustCompile(`^EXCLUDE_OBJECT_DEFINE NAME=([^\t\n\v\f\r ]+?)(?:_id_[0-9]+_copy_[0-9]+)?(?:` + ws + `|$)`),
		regexp.MustCompile(`^; printing object (.+?)(?: id:[0-9]+ copy [0-9]+)?` + ws + `*$`),
	}
	modelExtensions = []string{".stl", ".3mf", ".step", ".stp", ".obj", ".amf"}
)

// stem is pathlib's PurePath.stem: the name without its last suffix. A
// name that starts or ends with its only dot has no suffix.
func stem(name string) string {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return name
	}
	return name[:i]
}

// gcodeStem also cuts ".gcode" from a foo.gcode.3mf-style double extension.
func gcodeStem(name string) string { return strings.TrimSuffix(stem(name), ".gcode") }

// baseName is pathlib's Path(p).name on this OS.
func baseName(p string) string {
	if filepath.Separator == '\\' {
		return windowsName(p)
	}
	return posixName(p)
}

// lastPart is the last part of p split at seps, without the empty and "."
// parts pathlib drops; "" when there is none.
func lastPart(p, seps string) string {
	parts := strings.FieldsFunc(p, func(r rune) bool { return strings.ContainsRune(seps, r) })
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] != "." {
			return parts[i]
		}
	}
	return ""
}

// posixName is PurePosixPath(p).name: "a/b/" is "b", "a/." is "a", "/" is "".
func posixName(p string) string { return lastPart(p, "/") }

// windowsName is PureWindowsPath(p).name: / and \ both separate, and the
// drive ("C:") or the UNC share (\\server\share) is not part of the name.
func windowsName(p string) string {
	if _, size := utf8.DecodeRuneInString(p); size > 0 && strings.HasPrefix(p[size:], ":") {
		return lastPart(p[size+1:], `/\`)
	}
	if len(p) >= 2 && strings.ContainsRune(`/\`, rune(p[0])) && strings.ContainsRune(`/\`, rune(p[1])) {
		parts := strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
		if len(parts) <= 2 {
			return "" // \\server\share is the drive
		}
		return lastPart(strings.Join(parts[2:], "/"), "/")
	}
	return lastPart(p, `/\`)
}

// pyInt is int() of a run of Unicode decimal digits, what a \d+ group in a
// str pattern holds: int("١٠") is 10. ok is false for "" or an overflow.
func pyInt(s string) (int, bool) {
	n := 0
	for _, r := range s {
		d := digitValue(r)
		if d < 0 || n > (math.MaxInt-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, s != ""
}

// digitValue is the value of a decimal digit (category Nd), or -1. Unicode
// puts each set of decimal digits in a run from its zero to its nine, so
// the value is the distance from the start of the run, modulo 10.
func digitValue(r rune) int {
	if !unicode.Is(unicode.Nd, r) {
		return -1
	}
	n := 0
	for unicode.Is(unicode.Nd, r-rune(n)-1) {
		n++
	}
	return n % 10
}

// NamesFromPath is the project and plate from a file name. Bambu Studio
// exports <project>_plate_<n>.gcode; a plain name is the project with no
// plate.
func NamesFromPath(path string) (project, plate string) {
	s := gcodeStem(baseName(path))
	if m := plateRE.FindStringSubmatch(s); m != nil {
		return m[1], "Plate " + m[2]
	}
	return s, ""
}

// looksTemp is looks_temp: a slicer temp file's name (.12494.0, any dot
// file), never a project's.
func looksTemp(name string) bool {
	s := gcodeStem(name)
	return s == "" || strings.HasPrefix(s, ".") || tempStemRE.MatchString(s)
}

// stripModelExtension is strip_model_extension: cutlery.stl -> cutlery.
func stripModelExtension(name string) string {
	name = pyfmt.Strip(name)
	for _, ext := range modelExtensions {
		if len(name) > len(ext) && strings.ToLower(name[len(name)-len(ext):]) == ext {
			return pyfmt.Strip(name[:len(name)-len(ext)])
		}
	}
	return name
}

// readCapped is _read_capped: at most limit bytes of a regular file
// directly in inside, never through a symlink.
func readCapped(path, inside string, limit int) ([]byte, bool) {
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, false
	}
	if real, err = filepath.Abs(real); err != nil || filepath.Dir(real) != inside {
		return nil, false
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return nil, false
	}
	return data, true
}

// bambuTempNames is _bambu_temp_names: (project, plate) from Bambu Studio's
// temp project folder. found is false when the path is not that layout;
// project is "" when nothing there names it.
func bambuTempNames(path string) (project, plate string, found bool) {
	m := bambuTempGCodeRE.FindStringSubmatch(gcodeStem(baseName(path)))
	parent := filepath.Dir(path)
	folder := filepath.Dir(parent)
	if m == nil || filepath.Base(parent) != "Metadata" || !bambuTempDirRE.MatchString(filepath.Base(folder)) {
		return "", "", false
	}
	real, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return "", "", false
	}
	if real, err = filepath.Abs(real); err != nil {
		return "", "", false
	}
	index, ok := pyInt(m[1]) // 0-based; the slicer counts plates from 1
	if !ok {
		return "", "", false
	}
	if raw, ok := readCapped(filepath.Join(real, "origin.txt"), real, nameReadCap); ok && len(raw) > 0 {
		if lines := pyfmt.SplitLines(pyfmt.Strip(pyfmt.Decode(raw))); len(lines) > 0 {
			if named := windowsName(pyfmt.Strip(lines[0])); !looksTemp(named) {
				project = stripModelExtension(named)
			}
		}
	}
	plateName, objects := autosaveNames(real, index+1)
	if project == "" && len(objects) > 0 {
		project = stripModelExtension(objects[0])
	}
	if plateName == "" {
		plateName = "Plate " + strconv.Itoa(index+1)
	}
	return project, plateName, true
}

// autosaveNames is _autosave_names: (plate name, object names on that
// plate) from the first readable autosave .3mf in the folder, by name.
func autosaveNames(folder string, plateID int) (string, []string) {
	entries, err := os.ReadDir(folder) // sorted by name
	if err != nil {
		return "", nil
	}
	for _, e := range entries {
		// HasSuffix: the autosave of a project never saved is named just ".3mf"
		if !strings.HasSuffix(strings.ToLower(e.Name()), ".3mf") {
			continue
		}
		path := filepath.Join(folder, e.Name())
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Size() > autosaveSizeCap {
			continue
		}
		if plate, names, err := readAutosave(path, plateID); err == nil {
			return plate, names
		}
	}
	return "", nil
}

func readAutosave(path string, plateID int) (string, []string, error) {
	z, err := zip.OpenReader(path)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = z.Close() }()
	var member *zip.File
	for _, f := range z.File { // the last of that name, as ZipFile.getinfo
		if f.Name == "Metadata/model_settings.config" {
			member = f
		}
	}
	if member == nil {
		return "", nil, errors.New("no Metadata/model_settings.config")
	}
	if member.UncompressedSize64 > configReadCap {
		return "", nil, errors.New("model_settings.config is too big")
	}
	rc, err := member.Open()
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, configReadCap))
	if err != nil {
		return "", nil, err
	}
	return modelSettingsNames(data, plateID)
}

type metadata struct {
	Key   string `xml:"key,attr"`
	Value string `xml:"value,attr"`
}

func metaValue(list []metadata, key string) string {
	for _, m := range list {
		if m.Key == key {
			return pyfmt.Strip(m.Value)
		}
	}
	return ""
}

// modelSettingsNames is _model_settings_names: the objects placed on plate
// plateID, or every object when the plate lists none. A file with a DTD is
// refused: the slicer writes none, and entities are the only way small XML
// expands into a lot.
func modelSettingsNames(data []byte, plateID int) (string, []string, error) {
	if bytes.Contains(data, []byte("<!DOCTYPE")) || bytes.Contains(data, []byte("<!ENTITY")) {
		return "", nil, errors.New("model_settings.config has a DTD")
	}
	var root struct {
		Objects []struct {
			ID   string     `xml:"id,attr"`
			Meta []metadata `xml:"metadata"`
		} `xml:"object"`
		Plates []struct {
			Meta      []metadata `xml:"metadata"`
			Instances []struct {
				Meta []metadata `xml:"metadata"`
			} `xml:"model_instance"`
		} `xml:"plate"`
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return "", nil, err
	}
	var order []string // a dict keeps the first position of a repeated id
	objects := map[string]string{}
	for _, o := range root.Objects {
		if _, seen := objects[o.ID]; !seen {
			order = append(order, o.ID)
		}
		objects[o.ID] = metaValue(o.Meta, "name")
	}
	plateName := ""
	var onPlate []string
	for _, p := range root.Plates {
		if metaValue(p.Meta, "plater_id") == strconv.Itoa(plateID) {
			plateName = metaValue(p.Meta, "plater_name")
			onPlate = nil
			for _, inst := range p.Instances {
				onPlate = append(onPlate, objects[metaValue(inst.Meta, "object_id")])
			}
		}
	}
	var names []string
	for _, n := range onPlate {
		if n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		for _, id := range order {
			if n := objects[id]; n != "" {
				names = append(names, n)
			}
		}
	}
	seen := map[string]bool{}
	unique := []string{}
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			unique = append(unique, n)
		}
	}
	return plateName, unique, nil
}

// gcodeObjectName is gcode_object_name: the first object the G-code names
// in its first 8 MiB, read in lines of at most 64 KiB, or "".
func gcodeObjectName(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 64*1024)
	for read := 0; read < labelScanBytes; {
		line, err := r.ReadSlice('\n')
		if len(line) == 0 {
			return ""
		}
		read += len(line)
		for _, rx := range objectLabelREs {
			if m := rx.FindSubmatch(line); m != nil {
				return pyfmt.Strip(pyfmt.Decode(m[1]))
			}
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return ""
		}
	}
	return ""
}

// SliceNames is slice_names: (project, plate) from the first source that
// names the slice. A temp name is never sent.
func SliceNames(path string) (project, plate string) {
	defer func() {
		if r := recover(); r != nil {
			project, plate = "", "" // a name is never worth failing a slice
		}
	}()
	if source := os.Getenv("SLIC3R_PP_OUTPUT_NAME"); source != "" && !looksTemp(baseName(source)) {
		p, pl := NamesFromPath(source)
		return stripModelExtension(p), pl
	}
	p, pl, found := bambuTempNames(path)
	if found && p != "" {
		return p, pl
	}
	if !found {
		pl = ""
	}
	if label := stripModelExtension(gcodeObjectName(path)); label != "" {
		return label, pl
	}
	if looksTemp(baseName(path)) {
		return "", pl
	}
	p, fromName := NamesFromPath(path)
	if fromName == "" {
		fromName = pl
	}
	return stripModelExtension(p), fromName
}
