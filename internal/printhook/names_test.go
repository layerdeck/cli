package printhook

import (
	"archive/zip"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// modelSettings is Bambu Studio's model_settings.config as its autosave
// holds it (cut down from a real one): objects with their names, plates
// naming the objects on them. MODEL_SETTINGS in test_layerdeck_print.py.
const modelSettings = `<?xml version="1.0" encoding="UTF-8"?>
<config>
  <object id="1">
    <metadata key="name" value="cutlery-organizer-front-right.stl"/>
    <part id="65537" subtype="normal_part"><metadata key="name" value="part.stl"/></part>
  </object>
  <object id="2">
    <metadata key="name" value="lid.STEP"/>
  </object>
  <plate>
    <metadata key="plater_id" value="1"/>
    <metadata key="plater_name" value=""/>
    <model_instance><metadata key="object_id" value="1"/><metadata key="instance_id" value="0"/></model_instance>
  </plate>
  <plate>
    <metadata key="plater_id" value="2"/>
    <metadata key="plater_name" value="Lids"/>
    <model_instance><metadata key="object_id" value="2"/><metadata key="instance_id" value="0"/></model_instance>
  </plate>
</config>
`

func strp(s string) *string { return &s }

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeAutosave(t *testing.T, path, settings string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	z := zip.NewWriter(f)
	for name, text := range map[string]string{"3D/3dmodel.model": "<model/>", "Metadata/model_settings.config": settings} {
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, text)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// bambuTree copies Bambu Studio's temp layout under root:
// bamboo_model/<day>/<time#pid#n>/ with Metadata/.<pid>.<plate index>.gcode,
// origin.txt (when origin is not nil) and an autosave named autosave+".3mf"
// (when settings is not nil). It returns the G-code's path.
func bambuTree(t *testing.T, root string, plateIndex int, origin *string, autosave string, settings *string) string {
	t.Helper()
	folder := filepath.Join(root, "bamboo_model", "Wed_Dec_02", "08_53_40#12494#7")
	gcode := filepath.Join(folder, "Metadata", ".12494."+strconv.Itoa(plateIndex)+".gcode")
	writeFile(t, gcode, "; HEADER_BLOCK_START\nG1 X1\n")
	if origin != nil {
		writeFile(t, filepath.Join(folder, "origin.txt"), *origin)
	}
	if settings != nil {
		writeAutosave(t, filepath.Join(folder, autosave+".3mf"), *settings)
	}
	return gcode
}

func checkNames(t *testing.T, path, wantProject, wantPlate string) {
	t.Helper()
	if project, plate := SliceNames(path); project != wantProject || plate != wantPlate {
		t.Errorf("SliceNames(%s) = %q, %q; want %q, %q", path, project, plate, wantProject, wantPlate)
	}
}

func TestPlateAndProjectFromTheFileName(t *testing.T) {
	cases := map[string][2]string{
		"/tmp/Benchy_plate_1.gcode":     {"Benchy", "Plate 1"},
		"/tmp/plate_3.gcode":            {"", "Plate 3"},
		"/tmp/benchy.gcode":             {"benchy", ""},
		"/tmp/Benchy_plate_2.gcode.3mf": {"Benchy", "Plate 2"},
		"/tmp/.12494.0.gcode":           {".12494.0", ""}, // what 1.6.9 sent; SliceNames never does
		"/tmp/part_plate_12.gcode":      {"part", "Plate 12"},
		"/tmp/part_plate_\u0662.gcode":  {"part", "Plate \u0662"}, // Arabic-Indic 2: \d in a str pattern is any Nd digit
		"/tmp/part_plate_1\n.gcode":     {"part", "Plate 1"},      // Python's $ also matches before a final newline
	}
	for in, want := range cases {
		project, plate := NamesFromPath(filepath.FromSlash(in))
		if project != want[0] || plate != want[1] {
			t.Errorf("NamesFromPath(%q) = %q, %q; want %q, %q", in, project, plate, want[0], want[1])
		}
	}
}

// The user's slices: an STL imported into a project never saved, sliced
// for a P2S. Bambu Studio passed .12494.0 in SLIC3R_PP_OUTPUT_NAME too.
func TestTheReportedBugIsNamedAfterTheObject(t *testing.T) {
	gcode := bambuTree(t, t.TempDir(), 0, nil, "", strp(modelSettings))
	t.Setenv("SLIC3R_PP_OUTPUT_NAME", gcode)
	checkNames(t, gcode, "cutlery-organizer-front-right", "Plate 1")
}

func TestATempFileNameIsNeverAProjectName(t *testing.T) {
	gcode := bambuTree(t, t.TempDir(), 0, nil, "", nil)
	for _, env := range []string{"", gcode} {
		t.Setenv("SLIC3R_PP_OUTPUT_NAME", env)
		checkNames(t, gcode, "", "Plate 1")
	}
	if !looksTemp(".12494.0.gcode") || !looksTemp("12494.0.gcode") || !looksTemp(".hidden.gcode") || looksTemp("Benchy.gcode") {
		t.Error("looksTemp")
	}
}

func TestOriginTxtNamesASavedProject(t *testing.T) {
	root := t.TempDir()
	gcode := bambuTree(t, root, 0, strp("/home/me/prints/Kitchen drawer.3mf\n"), "", strp(modelSettings))
	checkNames(t, gcode, "Kitchen drawer", "Plate 1")
	folder := filepath.Join(root, "w", "11_00_00#1#3")
	windows := filepath.Join(folder, "Metadata", ".1.0.gcode")
	writeFile(t, windows, "; HEADER_BLOCK_START\n")
	writeFile(t, filepath.Join(folder, "origin.txt"), `C:\Users\me\box-project.3mf`)
	if project, _ := SliceNames(windows); project != "box-project" {
		t.Errorf("project %q", project)
	}
}

func TestThePlateNameAndTheObjectsOfThatPlate(t *testing.T) {
	checkNames(t, bambuTree(t, t.TempDir(), 1, nil, "", strp(modelSettings)), "lid", "Lids")
}

// Plate index 10 is the slicer's plate 11. No plate in the settings has
// that id, so every object counts and the plate gets the default name.
func TestATwoDigitPlateIndex(t *testing.T) {
	checkNames(t, bambuTree(t, t.TempDir(), 10, nil, "", strp(modelSettings)), "cutlery-organizer-front-right", "Plate 11")
}

// Python's str patterns take any Unicode decimal digit, and int() reads it.
func TestUnicodeDigitsInBambuStudiosTempNames(t *testing.T) {
	folder := filepath.Join(t.TempDir(), "08_53_40#12494#7")
	gcode := filepath.Join(folder, "Metadata", ".\u0661\u0662.\u0661\u0660.gcode") // .١٢.١٠
	writeFile(t, gcode, "G1 X1\n")
	checkNames(t, gcode, "", "Plate 11")
	if !looksTemp("\u0661.\u0662.gcode") || !looksTemp(".1.2\n.gcode") {
		t.Error("looksTemp must take Unicode digits and a final newline, as _TEMP_STEM_RE does")
	}
	for in, want := range map[string]int{"0": 0, "42": 42, "\u0661\u0660": 10, "\U0001D7D8": 0, "\uff19": 9} {
		if got, ok := pyInt(in); !ok || got != want {
			t.Errorf("pyInt(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
}

// PureWindowsPath(p).name and PurePosixPath(p).name, checked against
// Python 1.6.12's pathlib.
func TestPathNamesAsPathlibGivesThem(t *testing.T) {
	windows := map[string]string{
		`C:\Users\me\box.3mf\`: "box.3mf",
		`C:\a\b/`:              "b",
		`C:box.3mf`:            "box.3mf",
		`\\srv\share\`:         "",
		`\\srv\share\x.3mf`:    "x.3mf",
		`a\.`:                  "a",
		`a\..`:                 "..",
		`/home/me/x.3mf//`:     "x.3mf",
		`C:`:                   "",
		`C:\`:                  "",
		`a/./`:                 "a",
	}
	for in, want := range windows {
		if got := windowsName(in); got != want {
			t.Errorf("windowsName(%q) = %q, want %q", in, got, want)
		}
	}
	posix := map[string]string{"/a/b/": "b", "a/.": "a", "a/..": "..", "/": "", "": "", ".": "", "a//b": "b"}
	for in, want := range posix {
		if got := posixName(in); got != want {
			t.Errorf("posixName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSymlinksAndBadAutosavesAreIgnored(t *testing.T) {
	root := t.TempDir()
	gcode := bambuTree(t, root, 0, nil, "", strp("<config><object id='1'>")) // broken XML
	if runtime.GOOS != "windows" {
		outside := filepath.Join(root, "outside.txt")
		writeFile(t, outside, "secret-project.3mf")
		if err := os.Symlink(outside, filepath.Join(filepath.Dir(filepath.Dir(gcode)), "origin.txt")); err != nil {
			t.Fatal(err)
		}
	}
	checkNames(t, gcode, "", "Plate 1")
	bomb := `<?xml version="1.0"?><!DOCTYPE c [<!ENTITY a "aaaa">]><config><object id="1"/></config>`
	if _, _, err := modelSettingsNames([]byte(bomb), 1); err == nil {
		t.Error("a DTD was accepted")
	}
}

func TestAVanishedFolderFallsBackQuietly(t *testing.T) {
	checkNames(t, filepath.Join(t.TempDir(), "gone", "08_00_00#5#7", "Metadata", ".5.0.gcode"), "", "")
}

func TestTheOutputNameWinsAndLosesItsExtension(t *testing.T) {
	gcode := bambuTree(t, t.TempDir(), 0, nil, "", strp(modelSettings))
	t.Setenv("SLIC3R_PP_OUTPUT_NAME", "/home/me/Benchy.stl_plate_2.gcode")
	checkNames(t, gcode, "Benchy", "Plate 2")
}

func TestOrcaSlicerObjectLabels(t *testing.T) {
	cases := map[string]string{
		"EXCLUDE_OBJECT_DEFINE NAME=Gear_box.stl_id_0_copy_0 CENTER=10,10 POLYGON=[[1,1]]\n": "Gear_box",
		"; printing object Gear box.stl id:0 copy 0\n":                                       "Gear box",
		"; printing object Gear box.3mf\n":                                                   "Gear box",
	}
	for line, want := range cases {
		gcode := filepath.Join(t.TempDir(), ".4711.0.gcode")
		writeFile(t, gcode, "; generated by OrcaSlicer 2.3.0\n; HEADER_BLOCK_END\n"+line+"G1 X1\n")
		checkNames(t, gcode, want, "")
	}
}

func TestBambuGCodeHasNoObjectNames(t *testing.T) {
	if got := gcodeObjectName(filepath.Join("..", "..", "testdata", "bambu_studio_tail.gcode")); got != "" {
		t.Errorf("label %q", got)
	}
}

func TestPlainFileNamesAndTempLookingNames(t *testing.T) {
	for name, want := range map[string][2]string{
		"Benchy_plate_3.gcode": {"Benchy", "Plate 3"},
		"Benchy.stl.gcode":     {"Benchy", ""},
		".12494.0.gcode":       {"", ""},
		"12494.0.gcode":        {"", ""},
		".hidden.gcode":        {"", ""},
	} {
		gcode := filepath.Join(t.TempDir(), name)
		writeFile(t, gcode, "G1 X1\n")
		checkNames(t, gcode, want[0], want[1])
	}
}

func TestModelExtensionsAreCut(t *testing.T) {
	for in, want := range map[string]string{
		"a.stl": "a", "a.STL": "a", "a.3mf": "a", "a.step": "a", "a.obj": "a", "a.b": "a.b", ".stl": ".stl", " b.amf ": "b",
	} {
		if got := stripModelExtension(in); got != want {
			t.Errorf("stripModelExtension(%q) = %q, want %q", in, got, want)
		}
	}
}
