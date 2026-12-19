package gcode

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// flushGCode is the recorded Bambu tail with tool changes in front of it,
// as FlushEstimate.gcode in test_layerdeck_print.py builds it. The tail's
// flush matrix is 0,183,635,0 (white to black 183 mm³, black to white
// 635 mm³) and its densities are 1.27 and 1.28.
func flushGCode(t *testing.T, body string, edit func(string) string) string {
	t.Helper()
	raw, err := os.ReadFile(fixturePath("bambu_studio_tail.gcode"))
	if err != nil {
		t.Fatal(err)
	}
	tail := string(raw)
	if edit != nil {
		tail = edit(tail)
	}
	path := filepath.Join(t.TempDir(), "flush.gcode")
	if err := os.WriteFile(path, []byte("; HEADER_BLOCK_START\nG28\n"+body+tail), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustScan(t *testing.T, path string) Scan {
	t.Helper()
	s, err := ScanToolpath(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestHashFileIsTheScansHash(t *testing.T) {
	for _, path := range []string{
		fixturePath("bambu_studio_full_small.gcode"),
		fixturePath("bambu_studio_tail.gcode"),
		writeGCode(t, "; header\r\nG28\r\n  ; indented comment\r\nG1 X1 ; trailing\r\nG1 X"+strings.Repeat("9", 100_000)+"\nG1 Y2"),
	} {
		got, err := HashFile(path)
		if want := mustScan(t, path).Hash; err != nil || got != want {
			t.Errorf("HashFile(%s) = %q, %v; want %q", filepath.Base(path), got, err, want)
		}
	}
	if _, err := HashFile(filepath.Join(t.TempDir(), "missing.gcode")); err == nil {
		t.Error("a missing file hashed")
	}
}

// BenchmarkHashFile hashes about 40 MB of G-code, the size of
// a long print the bridge hashes once per job: allocations must not grow
// with the file.
func BenchmarkHashFile(b *testing.B) {
	raw, err := os.ReadFile(fixturePath("bambu_studio_full_small.gcode"))
	if err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(b.TempDir(), "big.gcode")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	size := 0
	for size < 40<<20 {
		n, err := f.Write(raw)
		if err != nil {
			b.Fatal(err)
		}
		size += n
	}
	if err := f.Close(); err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(size))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := HashFile(path); err != nil {
			b.Fatal(err)
		}
	}
}

func TestHashIgnoresCommentLines(t *testing.T) {
	// Bambu Studio writes a timestamp into the header on every slice. If it
	// changed the hash, every re-slice would be a new print.
	a := mustScan(t, writeGCode(t, "; generated at 10:00\nG28\nG1 X10 Y10\n; filament used [g] = 1.0\n")).Hash
	b := mustScan(t, writeGCode(t, "; generated at 10:05\nG28\nG1 X10 Y10\n; filament used [g] = 1.0\n")).Hash
	c := mustScan(t, writeGCode(t, "; generated at 10:00\nG28\nG1 X10 Y11\n")).Hash
	if a != b {
		t.Error("a comment changed the hash")
	}
	if a == c {
		t.Error("a changed move did not change the hash")
	}
}

func TestHashIsTheSHA256OfTheLinesThatAreNotComments(t *testing.T) {
	long := "G1 X1 ; " + strings.Repeat("x", 100_000) + "\n" // longer than any line buffer
	got := mustScan(t, writeGCode(t, "; header\n"+long+"  ; indented comment\nG28")).Hash
	sum := sha256.Sum256([]byte(long + "G28"))
	if got != hex.EncodeToString(sum[:]) {
		t.Errorf("hash %s, want %s", got, hex.EncodeToString(sum[:]))
	}
}

func TestChangesAreCountedPerOrderedPair(t *testing.T) {
	s := mustScan(t, flushGCode(t, "T0\nG1 X1\nT1\nG1\nT0\nT0\nT1\nT255\n", nil))
	want := map[Change]int{{0, 1}: 2, {1, 0}: 1, {1, 255}: 1}
	if !reflect.DeepEqual(s.Changes, want) {
		t.Errorf("changes %v, want %v", s.Changes, want)
	}
}

func TestRelativeAndAbsoluteExtrusionAgree(t *testing.T) {
	rel := "M83\nM73 L1\nT0\nG1 X1 E1\nG1 E-0.5\nG1 E0.5\nM73 L2\nG1 X2 E2\n"
	abs := "M82\nM73 L1\nT0\nG92 E0\nG1 X1 E1\nG1 E0.5\nG1 E1\nM73 L2\nG1 X2 E3\n"
	for _, text := range []string{rel, abs} {
		if got := mustScan(t, writeGCode(t, text)).Raw[0]; !reflect.DeepEqual(got, []float64{0, 1, 2}) {
			t.Errorf("raw %v for %q", got, text)
		}
	}
}

func TestLayerCommentsCountLayersWhenThereIsNoM73(t *testing.T) {
	got := mustScan(t, writeGCode(t, "M83\nT0\nG1 E3\n; CHANGE_LAYER\nG1 E1\n;LAYER_CHANGE\nG1 E2\n")).Raw[0]
	if !reflect.DeepEqual(got, []float64{3, 1, 2}) {
		t.Errorf("raw %v", got)
	}
}

func TestM73WinsOverLayerComments(t *testing.T) {
	got := mustScan(t, writeGCode(t, "M83\nT0\nM73 L1\n; CHANGE_LAYER\nG1 E1\nM73 L2\n; CHANGE_LAYER\nG1 E2\n")).Raw[0]
	if !reflect.DeepEqual(got, []float64{0, 1, 2}) {
		t.Errorf("raw %v", got)
	}
}

func TestExtrusionBelongsToTheFilamentToolThatWasLoaded(t *testing.T) {
	got := mustScan(t, writeGCode(t, "M83\nM73 L1\nT0\nG1 E1\nM73 L2\nT1\nG1 E2\nT1000\n")).Raw
	want := map[int][]float64{0: {0, 1, 0}, 1: {0, 0, 2}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("raw %v, want %v", got, want)
	}
}

func TestATrailingLayerWithoutExtrusionStaysOnTheAxis(t *testing.T) {
	got := mustScan(t, writeGCode(t, "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L2\nG1 X5\nM73 L3\nG1 X6\n")).Raw[0]
	if !reflect.DeepEqual(got, []float64{0, 1, 0, 0}) {
		t.Errorf("raw %v", got)
	}
}

func TestAFilePastTheLayerCapHasNoProfileData(t *testing.T) {
	text := "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L20001\nG1 E1\n"
	s := mustScan(t, writeGCode(t, text))
	if len(s.Raw) != 0 || len(s.Loads) != 0 {
		t.Errorf("raw %v loads %v, want both empty", s.Raw, s.Loads)
	}
	if len(s.Hash) != 64 {
		t.Error("the file is still hashed in full")
	}
}

func TestAVerticalTabIsWhitespaceAsInPythonBytesPatterns(t *testing.T) {
	// Python's bytes \s matches \v and RE2's \s does not. The expected
	// values are what scan_toolpath in layerdeck_print.py 1.6.12 returns for
	// the same bytes.
	s := mustScan(t, writeGCode(t, "M82\n\vM73\vL1\nT0\n\vG92\vE0\n\vG1 X1\vE2\nM73 L2\n\vT1\n\vM83\n\vG1 E3\n"))
	if want := map[int][]float64{0: {0, 2, 0}, 1: {0, 0, 3}}; !reflect.DeepEqual(s.Raw, want) {
		t.Errorf("raw %v, want %v", s.Raw, want)
	}
	if want := map[int][]int{0: {1}, 1: {2}}; !reflect.DeepEqual(s.Loads, want) {
		t.Errorf("loads %v, want %v", s.Loads, want)
	}
	if want := map[Change]int{{0, 1}: 1}; !reflect.DeepEqual(s.Changes, want) {
		t.Errorf("changes %v, want %v", s.Changes, want)
	}
	comments := mustScan(t, writeGCode(t, "M83\nT0\nG1 E3\n;\vCHANGE_LAYER\v\nG1 E1\n"))
	if want := []float64{3, 1}; !reflect.DeepEqual(comments.Raw[0], want) {
		t.Errorf("raw %v, want %v", comments.Raw[0], want)
	}
}

func TestLoadsAreRecordedPerToolAndARepeatedTIsNotALoad(t *testing.T) {
	got := mustScan(t, writeGCode(t, "T0\nT0\nM73 L1\nM73 L5\nT1\nM73 L9\nT0\nT1000\n")).Loads
	want := map[int][]int{0: {0, 9}, 1: {5}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loads %v, want %v", got, want)
	}
}
