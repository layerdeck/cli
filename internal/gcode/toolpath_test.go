package gcode

import (
	"bytes"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// ring is one closed polygon of 24 relative-E moves, with a travel to its
// start first (ring in test_layerdeck_print.py).
func ring(cx, cy, r, z float64) string {
	const n = 24
	lines := []string{fmt.Sprintf("G1 X%.3f Y%.3f Z%.2f F12000", cx+r, cy, z)}
	for s := 1; s <= n; s++ {
		a := 2 * math.Pi * float64(s) / n
		lines = append(lines, fmt.Sprintf("G1 X%.3f Y%.3f E%.4f", cx+r*math.Cos(a), cy+r*math.Sin(a), 2*math.Pi*r/n*0.03))
	}
	return strings.Join(lines, "\n") + "\n"
}

// bambuLike is a small Bambu-style slice: a purge line in the start G-code,
// then a cylinder whose lower half is filament 1 and upper half filament 2,
// changed with M620 S1A, with a prime tower beside it.
func bambuLike(layers int, colours string) string {
	var b strings.Builder
	b.WriteString("; HEADER_BLOCK_START\n; BambuStudio 02.09.02.62\n; HEADER_BLOCK_END\n")
	b.WriteString("M83\nG90\n; FEATURE: Custom\nM620 S0A\nT0\nG1 X20 Y1 Z0.3\nG1 X200 Y1 E20\n")
	for layer := 1; layer <= layers; layer++ {
		z := float64(layer) * 0.2
		fmt.Fprintf(&b, "; CHANGE_LAYER\nM73 L%d\n", layer)
		if layer == layers/2+1 {
			b.WriteString("M620 S1A\nT1\nM621 S1A\n; FEATURE: Prime tower\nG1 X230 Y230\nG1 X250 Y230 E5\nG1 X250 Y250 E5\n")
		}
		b.WriteString("; FEATURE: Outer wall\n" + ring(100, 100, 10, z))
		b.WriteString("; FEATURE: Sparse infill\nG1 X95 Y100\nG1 X105 Y100 E0.5\n")
	}
	fmt.Fprintf(&b, "; FEATURE: Custom\nM620 S65535\nT65535\n; filament_colour = %s\n", colours)
	return b.String()
}

func mustToolpath(t *testing.T, path string) *Toolpath {
	t.Helper()
	tp, err := ReadToolpath(path)
	if err != nil {
		t.Fatal(err)
	}
	return tp
}

func TestMovesAreReadWithTheirToolAndWithoutPurgeAndTower(t *testing.T) {
	tp := mustToolpath(t, writeGCode(t, bambuLike(10, "#FF0000;#0000FF")))
	first := tp.Layers[0]
	if n := outerIn(tp, first, tp.Len()); n != 10*24 {
		t.Fatalf("%d segments drawn, want 240: only the ring, not the purge, tower or infill", n)
	}
	if n := tp.Len() - first - 10*24; n != 10 {
		t.Fatalf("%d infill segments kept, want 10, one a layer", n)
	}
	for k := first; k < tp.Len(); k++ {
		if tp.Meta[2*k+1] == classInner {
			continue
		}
		x0, y0, x1, y1 := float64(tp.Seg[5*k]), float64(tp.Seg[5*k+1]), float64(tp.Seg[5*k+2]), float64(tp.Seg[5*k+3])
		if math.Abs(math.Hypot(x0-100, y0-100)-10) >= 0.005 || math.Abs(math.Hypot(x1-100, y1-100)-10) >= 0.005 {
			t.Fatalf("segment %d is off the ring", k)
		}
		wantTool := byte(0)
		if outerIn(tp, first, k) >= 5*24 {
			wantTool = 1
		}
		if tp.Meta[2*k] != wantTool {
			t.Fatalf("segment %d has tool %d, want %d", k, tp.Meta[2*k], wantTool)
		}
	}
	if len(tp.Layers) != 10 {
		t.Errorf("%d layers", len(tp.Layers))
	}
}

func TestExtrusionModesOffsetsAndRelativeMoves(t *testing.T) {
	text := "; LAYER_CHANGE\n" +
		"M82\nG90\nG92 E0\n" +
		"G1 X0 Y0 Z0.2\n" +
		"G1 X10 Y0 E1\n" + // extrudes
		"G1 X10 Y10 E1\n" + // same E: a travel in absolute mode
		"G1 X0 Y10 E0.5\n" + // E goes down: a retraction, not drawn
		"G92 E0\n" +
		"G1 X0 Y20 E0.4\n" + // extrudes after the reset
		"M83\nG91\n" +
		"G1 X5 Y0 E0.2\n" + // relative: to (5, 20)
		"G1 X0 Y0 Z0.2 E0.1\n" + // no XY change: not a segment
		"G90\n" +
		"G1 X5 Y30 E0.3\n"
	tp := mustToolpath(t, writeGCode(t, text))
	var got [][5]float64
	for k := 0; k < tp.Len(); k++ {
		var s [5]float64
		for i := range s {
			s[i] = pyfmt.Round(float64(tp.Seg[5*k+i]), 3)
		}
		got = append(got, s)
	}
	want := [][5]float64{{0, 0, 10, 0, 0.2}, {0, 10, 0, 20, 0.2}, {0, 20, 5, 20, 0.2}, {5, 20, 5, 30, 0.4}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("segments %v, want %v", got, want)
	}
}

func TestArcsBecomeChordsOnTheCircle(t *testing.T) {
	// A counter-clockwise half circle from (20, 10) to (0, 10) around (10, 10).
	tp := mustToolpath(t, writeGCode(t, "; LAYER_CHANGE\nM83\nG1 X20 Y10 Z1\nG3 X0 Y10 I-10 J0 E2\n"))
	if tp.Len() <= 8 {
		t.Fatalf("%d chords", tp.Len())
	}
	for k := 0; k < tp.Len(); k++ {
		x, y := float64(tp.Seg[5*k+2]), float64(tp.Seg[5*k+3])
		if math.Abs(math.Hypot(x-10, y-10)-10) >= 0.0005 {
			t.Fatalf("point %d (%v, %v) is off the circle", k, x, y)
		}
		if y < 10-1e-4 {
			t.Fatalf("point %d is below the centre: counter-clockwise from 0° goes through y > 10", k)
		}
	}
	last := tp.Len() - 1
	if pyfmt.Round(float64(tp.Seg[5*last+2]), 3) != 0 || pyfmt.Round(float64(tp.Seg[5*last+3]), 3) != 10 {
		t.Error("the arc does not end at (0, 10)")
	}
	cw := mustToolpath(t, writeGCode(t, "; LAYER_CHANGE\nM83\nG1 X20 Y10 Z1\nG2 X0 Y10 I-10 J0 E2\n"))
	for k := 0; k < cw.Len(); k++ {
		if float64(cw.Seg[5*k+3]) > 10+1e-4 {
			t.Fatalf("clockwise point %d is above the centre", k)
		}
	}
}

func TestFeatureNamesOfEachSlicer(t *testing.T) {
	cases := map[string]byte{
		"Outer wall": classWall, "Inner wall": classWall, "Overhang wall": classWall,
		"WALL-OUTER": classWall, "External perimeter": classWall,
		"Top surface": classFlat, "Bottom surface": classFlat, "Bridge": classFlat,
		"Gap infill": classFlat, "SKIN": classFlat, "Top solid infill": classFlat,
		"Prime tower": classSkip, "Wipe tower": classSkip, "Skirt": classSkip, "Brim": classSkip,
		"Support interface": classSkip, "Ironing": classSkip, "Custom": classSkip,
		"Sparse infill": classInner, "Internal solid infill": classInner, "Solid infill": classInner, "FILL": classInner,
	}
	for name, want := range cases {
		if got := featureClass([]byte(name)); got != want {
			t.Errorf("%q is class %d, want %d", name, got, want)
		}
	}
}

func TestAThinnedReadSkipsWallsButKeepsFlatSurfaces(t *testing.T) {
	path := writeGCode(t, bambuLike(40, "#FF0000;#0000FF")+"; CHANGE_LAYER\n; FEATURE: Top surface\n"+ring(100, 100, 5, 9))
	full := mustToolpath(t, path)
	oldMax, oldBytes := RenderMaxSegments, BytesPerMove
	t.Cleanup(func() { RenderMaxSegments, BytesPerMove = oldMax, oldBytes })
	// The file now counts as huge: only every k-th layer's walls are read.
	RenderMaxSegments, BytesPerMove = 200, 1
	thin := mustToolpath(t, path)
	if thin.Len() >= full.Len() {
		t.Errorf("thinned read kept %d of %d", thin.Len(), full.Len())
	}
	if !bytes.Contains(thin.Meta, []byte{classFlat}) {
		t.Error("the thinned read lost the top surface")
	}
}

func TestToolpathBytesFollowPythonBytesRules(t *testing.T) {
	// The expected values are what read_toolpath in layerdeck_print.py
	// 1.6.12 returns for the same bytes, with the infill Python leaves out
	// kept as infill. Python's bytes \s matches \v, so
	// ";\vFEATURE:\vSparse infill" marks the infill and "M620\vS1A" loads
	// tool 1. float() on bytes takes "1_0" but refuses an Arabic-Indic digit,
	// so that E word is ignored and its move draws nothing.
	text := "; LAYER_CHANGE\nM83\nG1 X0 Y0 Z0.2\nG1 X10 Y0 E1\n" +
		";\vFEATURE:\vSparse infill\nG1 X10 Y10 E1\n" +
		";\vFEATURE: Outer wall\v\n;\vLAYER_CHANGE\nM620\vS1A\n" +
		"G1 X0 Y10 E1\nG1 X0 Y20 E\u0661\nG1 X5 Y20 E1_0\n"
	tp := mustToolpath(t, writeGCode(t, text))
	var got []float64
	for _, v := range tp.Seg {
		got = append(got, pyfmt.Round(float64(v), 3))
	}
	want := []float64{0, 0, 10, 0, 0.2, 10, 0, 10, 10, 0.2, 10, 10, 0, 10, 0.2, 0, 20, 5, 20, 0.2}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("segments %v, want %v", got, want)
	}
	if want := []byte{0, classWall, 0, classInner, 1, classWall, 1, classWall}; !bytes.Equal(tp.Meta, want) {
		t.Errorf("meta %v, want %v", tp.Meta, want)
	}
	if want := []int{0, 2}; !reflect.DeepEqual(tp.Layers, want) {
		t.Errorf("layers %v, want %v", tp.Layers, want)
	}
}
