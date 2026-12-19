package slicercache

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// minimalPNG is a valid 1x1 PNG header+payload.
var minimalPNG = []byte{
	0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
	0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4, 0x89,
	0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N', 'D', 0xae, 0x42, 0x60, 0x82,
}

const sampleGCode = `; HEADER_BLOCK_START
; BambuStudio 02.09.02.65
; total layer number: 6
; total filament weight [g] : 19.87
; filament_density: 1.27
; filament_diameter: 1.75
; HEADER_BLOCK_END
; CONFIG_BLOCK_START
; printer_model = Bambu Lab P2S
; nozzle_diameter = 0.4
; filament_colour = #BBBBBB
; CONFIG_BLOCK_END
; EXECUTABLE_BLOCK_START
M73 P0 R10
; CHANGE_LAYER
; Z_HEIGHT: 0.2
G92 E0
G1 X10 Y10 Z0.2 F6000
G1 X40 Y10 E2.0 F1200
G1 X40 Y40 E4.0
G1 X10 Y40 E6.0
G1 X10 Y10 E8.0
; CHANGE_LAYER
; Z_HEIGHT: 0.4
G1 X10 Y10 Z0.4 F6000
G1 X40 Y10 E10.0 F1200
G1 X40 Y40 E12.0
G1 X10 Y40 E14.0
G1 X10 Y10 E16.0
; CHANGE_LAYER
; Z_HEIGHT: 0.6
G1 X10 Y10 Z0.6 F6000
G1 X40 Y10 E18.0 F1200
G1 X40 Y40 E20.0
G1 X10 Y40 E22.0
G1 X10 Y10 E24.0
; CHANGE_LAYER
; Z_HEIGHT: 0.8
G1 X10 Y10 Z0.8 F6000
G1 X40 Y10 E26.0 F1200
G1 X40 Y40 E28.0
G1 X10 Y40 E30.0
G1 X10 Y10 E32.0
; CHANGE_LAYER
; Z_HEIGHT: 1.0
G1 X10 Y10 Z1.0 F6000
G1 X40 Y10 E34.0 F1200
G1 X40 Y40 E36.0
G1 X10 Y40 E38.0
G1 X10 Y10 E40.0
; CHANGE_LAYER
; Z_HEIGHT: 1.2
G1 X10 Y10 Z1.2 F6000
G1 X40 Y10 E42.0 F1200
G1 X40 Y40 E44.0
G1 X10 Y40 E46.0
G1 X10 Y10 E48.0
; EXECUTABLE_BLOCK_END
`

const multiFilamentGCode = `; HEADER_BLOCK_START
; BambuStudio 02.09.02.65
; total layer number: 12
; total filament weight [g] : 10.5, 3.25
; HEADER_BLOCK_END
G1 X10 Y10 Z0.2 F6000
`

func writeFileAt(t *testing.T, path string, data []byte, mt time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if !mt.IsZero() {
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
}

func makeSession(t *testing.T, root, day, sess string) (sessDir, metaDir string) {
	t.Helper()
	sessDir = filepath.Join(root, day, sess)
	metaDir = filepath.Join(sessDir, "Metadata")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return sessDir, metaDir
}

func intp(v int) *int { return &v }

func TestMatchesByOriginAndUsesFreshPlatePNG(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "bamboo_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#673730#59")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/cutlery_organizer-project.3mf\n"), now)
	writeFileAt(t, filepath.Join(meta, ".673730.0.gcode"), []byte(sampleGCode), now.Add(-20*time.Second))
	writeFileAt(t, filepath.Join(meta, "plate_1.png"), minimalPNG, now.Add(-20*time.Second))

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	got, err := store.Preview(context.Background(), driver.Job{
		Name:        "cutlery_organizer-project",
		File:        "/data/Metadata/plate_1.gcode",
		TotalLayers: intp(6),
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if got.Kind != "plate" || got.ContentType != "image/png" || got.Member != "Metadata/plate_1.png" {
		t.Fatalf("preview meta = (%q, %q, %q)", got.Kind, got.ContentType, got.Member)
	}
	if !bytes.Equal(got.PNG, minimalPNG) {
		t.Fatal("PNG bytes do not match plate_1.png")
	}
	if !slices.Equal(got.FilamentG, []float64{19.87}) {
		t.Fatalf("FilamentG = %v, want [19.87]", got.FilamentG)
	}
	if got.Match != driver.MatchLayers {
		t.Fatalf("Match = %q, want %q (name and layer count agree)", got.Match, driver.MatchLayers)
	}
	if want, _ := gcode.HashFile(filepath.Join(meta, ".673730.0.gcode")); want == "" || got.GCodeHash != want {
		t.Fatalf("GCodeHash = %q, want %q", got.GCodeHash, want)
	}
}

func TestANameMatchWithoutTheLayerCountSaysSo(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "bamboo_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#673730#59")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/cutlery_organizer-project.3mf\n"), now)
	writeFileAt(t, filepath.Join(meta, ".673730.0.gcode"), []byte(sampleGCode), now.Add(-20*time.Second))

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	got, err := store.Preview(context.Background(), driver.Job{Name: "cutlery_organizer-project", File: "/data/Metadata/plate_1.gcode"})
	if err != nil || got.Match != driver.MatchName {
		t.Fatalf("Match = %q, err = %v; want %q", got.Match, err, driver.MatchName)
	}
}

func TestStalePlatePNGPrefersRenderedToolpath(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "bamboo_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#673730#59")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/cutlery_organizer-project.3mf\n"), now)
	writeFileAt(t, filepath.Join(meta, ".673730.0.gcode"), []byte(sampleGCode), now.Add(-10*time.Second))
	// Unpacked from a .3mf saved two weeks earlier: older than the fresh slice.
	writeFileAt(t, filepath.Join(meta, "plate_1.png"), minimalPNG, now.Add(-14*24*time.Hour))

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	got, err := store.Preview(context.Background(), driver.Job{
		Name: "cutlery_organizer-project",
		File: "/data/Metadata/plate_1.gcode",
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if got.Kind != "rendered" || got.Member != "toolpath" || !bytes.HasPrefix(got.PNG, pngMagic) {
		t.Fatalf("got kind=%q member=%q len=%d, want rendered toolpath PNG", got.Kind, got.Member, len(got.PNG))
	}
	if !slices.Equal(got.FilamentG, []float64{19.87}) {
		t.Fatalf("FilamentG = %v, want [19.87]", got.FilamentG)
	}
}

func TestMatchesMultiPlateByPlateJSONObjectName(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "orcaslicer_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#1234#10")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/big_project.3mf\n"), now)
	// Plate 1 and Plate 2 both sliced; plate 2 has multiFilamentGCode.
	writeFileAt(t, filepath.Join(meta, ".1234.0.gcode"), []byte(sampleGCode), now.Add(-30*time.Second))
	writeFileAt(t, filepath.Join(meta, ".1234.1.gcode"), []byte(multiFilamentGCode), now.Add(-10*time.Second))
	writeFileAt(t, filepath.Join(meta, "plate_2.json"),
		[]byte(`{"bbox_objects":[{"name":"cutlery-organizer-rear-right"}]}`), now.Add(-30*time.Second))
	writeFileAt(t, filepath.Join(meta, "plate_2.png"), minimalPNG, now.Add(-10*time.Second))

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	got, err := store.Preview(context.Background(), driver.Job{
		Name:        "cutlery-organizer-rear-right.stl",
		File:        "/data/Metadata/plate_2.gcode",
		TotalLayers: intp(12),
	})
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	if !slices.Equal(got.FilamentG, []float64{10.5, 3.25}) {
		t.Fatalf("FilamentG = %v, want [10.5 3.25]", got.FilamentG)
	}
	if got.Member != "Metadata/plate_2.png" || !strings.HasSuffix(got.Path, ".1234.1.gcode") {
		t.Fatalf("member=%q path=%q", got.Member, got.Path)
	}
}

func TestRejectsLayerCountMismatch(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "bamboo_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#673730#59")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/finger-test-3.3mf\n"), now)
	writeFileAt(t, filepath.Join(meta, ".673730.0.gcode"), []byte(sampleGCode), now.Add(-10*time.Second)) // 6 layers

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	_, err := store.Preview(context.Background(), driver.Job{
		Name:        "finger-test-3",
		File:        "/data/Metadata/plate_1.gcode",
		TotalLayers: intp(294),
	})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound when total layers disagree", err)
	}
}

func TestSingleFreshFallbackAndAmbiguityRejection(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "bamboo_model")
	_, meta1 := makeSession(t, root, "Wed_Dec_16", "20_28_30#100#1")
	writeFileAt(t, filepath.Join(meta1, ".100.0.gcode"), []byte(sampleGCode), now.Add(-30*time.Second))

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	got, err := store.Preview(context.Background(), driver.Job{
		Name:        "renamed-subtask",
		File:        "/data/Metadata/plate_1.gcode",
		TotalLayers: intp(6),
	})
	if err != nil {
		t.Fatalf("single fresh fallback failed: %v", err)
	}
	if !slices.Equal(got.FilamentG, []float64{19.87}) || got.Match != driver.MatchRecent {
		t.Fatalf("FilamentG = %v, Match = %q", got.FilamentG, got.Match)
	}

	// A second fresh slice makes the unnamed fallback ambiguous.
	_, meta2 := makeSession(t, root, "Wed_Dec_16", "20_29_00#101#2")
	writeFileAt(t, filepath.Join(meta2, ".101.0.gcode"), []byte(sampleGCode), now.Add(-10*time.Second))
	if _, err := store.Preview(context.Background(), driver.Job{
		Name:        "renamed-subtask",
		File:        "/data/Metadata/plate_1.gcode",
		TotalLayers: intp(6),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ambiguous fallback = %v, want ErrNotFound", err)
	}
}

func TestIgnoresSymlinksTempAndStaleFiles(t *testing.T) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	base := t.TempDir()
	root := filepath.Join(base, "bamboo_model")
	sess, meta := makeSession(t, root, "Wed_Dec_16", "20_28_30#555#1")
	writeFileAt(t, filepath.Join(sess, "origin.txt"), []byte("/home/me/cube.3mf\n"), now)

	// .tmp file is ignored.
	writeFileAt(t, filepath.Join(meta, ".555.0.gcode.tmp"), []byte(sampleGCode), now)
	// Stale (> 24h) file is ignored.
	writeFileAt(t, filepath.Join(meta, ".555.1.gcode"), []byte(sampleGCode), now.Add(-25*time.Hour))
	// Symlinked gcode is ignored.
	outside := filepath.Join(base, "outside.gcode")
	writeFileAt(t, outside, []byte(sampleGCode), now)
	if err := os.Symlink(outside, filepath.Join(meta, ".555.0.gcode")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}

	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	if _, err := store.Preview(context.Background(), driver.Job{Name: "cube"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestRootsForLinuxIncludesFlatpak(t *testing.T) {
	roots := rootsFor("linux", "/tmp", func(k string) string {
		if k == "XDG_RUNTIME_DIR" {
			return "/run/user/1000"
		}
		return ""
	})
	want := []string{
		filepath.Join("/tmp", "bamboo_model"),
		filepath.Join("/tmp", "orcaslicer_model"),
		filepath.Join("/run/user/1000", ".flatpak", "com.bambulab.BambuStudio", "tmp", "bamboo_model"),
		filepath.Join("/run/user/1000", ".flatpak", "io.github.softfever.OrcaSlicer", "tmp", "orcaslicer_model"),
	}
	if !slices.Equal(roots, want) {
		t.Fatalf("roots = %q, want %q", roots, want)
	}
}

func buildBenchRoot(b *testing.B, now time.Time, freshPNG bool) string {
	b.Helper()
	root := filepath.Join(b.TempDir(), "bamboo_model")
	// Realistic ~256 KB G-code payload per session (enough to exercise header/tail scan).
	var big bytes.Buffer
	big.WriteString(sampleGCode)
	pad := strings.Repeat("G1 X20 Y20 E0.1\n", 4000)
	big.WriteString(pad)
	gcodeBytes := big.Bytes()

	for i := range 10 {
		sessDir := filepath.Join(root, "Wed_Dec_16", "20_28_30#100#"+string(rune('0'+i)))
		metaDir := filepath.Join(sessDir, "Metadata")
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			b.Fatal(err)
		}
		name := "other-project-" + string(rune('0'+i))
		if i == 5 {
			name = "target-project"
		}
		if err := os.WriteFile(filepath.Join(sessDir, "origin.txt"), []byte("/home/me/"+name+".3mf\n"), 0o600); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(metaDir, "plate_1.json"),
			[]byte(`{"bbox_objects":[{"name":"`+name+`"}]}`), 0o600); err != nil {
			b.Fatal(err)
		}
		gpath := filepath.Join(metaDir, ".100.0.gcode")
		if err := os.WriteFile(gpath, gcodeBytes, 0o600); err != nil {
			b.Fatal(err)
		}
		mt := now.Add(-time.Duration(i+10) * time.Minute)
		_ = os.Chtimes(gpath, mt, mt)
		ppath := filepath.Join(metaDir, "plate_1.png")
		if err := os.WriteFile(ppath, minimalPNG, 0o600); err != nil {
			b.Fatal(err)
		}
		pngTime := mt
		if !freshPNG {
			pngTime = mt.Add(-48 * time.Hour)
		}
		_ = os.Chtimes(ppath, pngTime, pngTime)
	}
	return root
}

func BenchmarkPreviewHitFreshPlate(b *testing.B) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := buildBenchRoot(b, now, true)
	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	job := driver.Job{Name: "target-project", File: "/data/Metadata/plate_1.gcode", TotalLayers: intp(6)}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got, err := store.Preview(context.Background(), job)
		if err != nil || got.Kind != "plate" || len(got.FilamentG) == 0 {
			b.Fatalf("Preview = %+v, %v", got, err)
		}
	}
}

func BenchmarkPreviewHitRendered(b *testing.B) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := buildBenchRoot(b, now, false)
	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	job := driver.Job{Name: "target-project", File: "/data/Metadata/plate_1.gcode", TotalLayers: intp(6)}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		got, err := store.Preview(context.Background(), job)
		if err != nil || got.Kind != "rendered" || len(got.FilamentG) == 0 {
			b.Fatalf("Preview = %+v, %v", got, err)
		}
	}
}

func BenchmarkPreviewMiss(b *testing.B) {
	now := time.Date(2026, 12, 16, 20, 30, 0, 0, time.UTC)
	root := buildBenchRoot(b, now, true)
	store := &Store{Roots: []string{root}, Now: func() time.Time { return now }}
	job := driver.Job{Name: "from-bambu-handy", File: "/data/Metadata/plate_1.gcode", TotalLayers: intp(294)}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := store.Preview(context.Background(), job); !errors.Is(err, ErrNotFound) {
			b.Fatalf("Preview = %v, want ErrNotFound", err)
		}
	}
}
