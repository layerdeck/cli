package gcode

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"math"
	"strings"
	"testing"
)

type pixel struct{ x, y, r, g, b int }

func opaquePixels(t *testing.T, data []byte) []pixel {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	n, ok := img.(*image.NRGBA)
	if !ok {
		t.Fatalf("decoded as %T, want *image.NRGBA", img)
	}
	var out []pixel
	for y := 0; y < n.Rect.Dy(); y++ {
		for x := 0; x < n.Rect.Dx(); x++ {
			o := y*n.Stride + 4*x
			if n.Pix[o+3] != 0 {
				out = append(out, pixel{x, y, int(n.Pix[o]), int(n.Pix[o+1]), int(n.Pix[o+2])})
			}
		}
	}
	return out
}

func renderedPNG(t *testing.T, path string) []byte {
	t.Helper()
	info, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	p := RenderedPreview(path, info, "iso")
	if p == nil {
		t.Fatal("nothing drawn")
	}
	if p.Kind != "rendered" || p.ContentType != "image/png" {
		t.Fatalf("preview %s %s", p.Kind, p.ContentType)
	}
	raw, err := base64.StdEncoding.DecodeString(p.DataB64)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestThePictureIsA256PxPNGInTheFilamentColours(t *testing.T) {
	data := renderedPNG(t, writeGCode(t, bambuLike(20, "#FF0000;#0000FF")))
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != 256 || cfg.Height != 256 {
		t.Fatalf("PNG %dx%d, %v", cfg.Width, cfg.Height, err)
	}
	pixels := opaquePixels(t, data)
	if len(pixels) <= 2000 {
		t.Fatalf("%d pixels drawn", len(pixels))
	}
	var reds, blues []pixel
	for _, p := range pixels {
		switch {
		case p.r > 2*max(p.g, p.b, 1):
			reds = append(reds, p)
		case p.b > 2*max(p.r, p.g, 1):
			blues = append(blues, p)
		}
	}
	if len(reds) <= 300 || len(blues) <= 300 || len(reds)+len(blues) != len(pixels) {
		t.Fatalf("%d red, %d blue, %d in all: every pixel is one of the two filaments", len(reds), len(blues), len(pixels))
	}
	if meanY(blues) >= meanY(reds) {
		t.Error("the blue half is printed second, on top: it must be drawn higher up")
	}
	for _, p := range pixels {
		if p.x <= 2 || p.x >= 253 || p.y <= 2 || p.y >= 253 {
			t.Fatalf("pixel (%d, %d) touches the edge", p.x, p.y)
		}
	}
}

func meanY(ps []pixel) float64 {
	sum := 0
	for _, p := range ps {
		sum += p.y
	}
	return float64(sum) / float64(len(ps))
}

func TestAFilamentWithoutAColourIsGrey(t *testing.T) {
	greys := 0
	for _, p := range opaquePixels(t, renderedPNG(t, writeGCode(t, bambuLike(10, "#FF0000;not-a-colour")))) {
		if p.r == p.g && p.g == p.b {
			greys++
		}
	}
	if greys <= 100 {
		t.Errorf("%d grey pixels", greys)
	}
}

func TestTheFixturesTwoFilamentsAreDrawnWhiteAndBlack(t *testing.T) {
	var light, dark []pixel
	for _, p := range opaquePixels(t, renderedPNG(t, fixturePath("bambu_studio_full_small.gcode"))) {
		if min(p.r, p.g, p.b) > 150 {
			light = append(light, p)
		}
		if max(p.r, p.g, p.b) < 30 {
			dark = append(dark, p)
		}
	}
	if len(light) <= 3000 || len(dark) <= 3000 {
		t.Fatalf("%d light, %d dark", len(light), len(dark))
	}
	if meanY(dark) >= meanY(light) {
		t.Error("the black 5 mm cube sits on top of the white 10 mm one")
	}
}

func TestABigFileIsThinnedByWholeLayersAndKeepsItsTop(t *testing.T) {
	full := mustToolpath(t, writeGCode(t, bambuLike(40, "#FF0000;#0000FF")+"; CHANGE_LAYER\n; FEATURE: Top surface\n"+ring(100, 100, 5, 9)))
	oldMax := RenderMaxSegments
	t.Cleanup(func() { RenderMaxSegments = oldMax })
	RenderMaxSegments = 200
	ranges := segmentsToDraw(full)
	drawn, flat := 0, false
	for _, r := range ranges {
		drawn += outerIn(full, r[0], r[1])
		if r[1]-r[0] != 25 && r[1] != full.Len() { // the ring and the infill line; the top ring alone
			t.Errorf("range %v is not one whole layer", r)
		}
		for k := r[0]; k < r[1]; k++ {
			flat = flat || full.Meta[2*k+1] == classFlat
		}
	}
	if drawn > 400 || !flat {
		t.Errorf("%d segments drawn, top surface kept: %v", drawn, flat)
	}
}

func TestTooLittleToDrawIsNoPreview(t *testing.T) {
	path := writeGCode(t, standIn)
	info, _ := Parse(path)
	if p := RenderedPreview(path, info, "iso"); p != nil {
		t.Errorf("preview from two moves: %+v", p.Kind)
	}
}

func TestAFailureDrawingGivesNoPreviewAndALogLine(t *testing.T) {
	logs := captureLog(t)
	if p := RenderedPreview(t.TempDir(), Info{}, "iso"); p != nil {
		t.Error("a preview from a folder")
	}
	if !strings.Contains(logs.String(), "toolpath") {
		t.Errorf("log %q", logs.String())
	}
}

// dome is a slice of a half sphere of radius r: each layer an outer wall and
// the top surface the next layer leaves uncovered, the way a slicer prints
// a curved top. Drawn by feature, it showed as rings.
func dome(r float64) string {
	var b strings.Builder
	b.WriteString("M83\nG90\n")
	const h = 0.2
	radius := func(z float64) float64 { return math.Sqrt(max(0, r*r-z*z)) }
	for layer := 1; float64(layer)*h < r; layer++ {
		z := float64(layer) * h
		fmt.Fprintf(&b, "; CHANGE_LAYER\n; FEATURE: Outer wall\n")
		b.WriteString(ring(100, 100, radius(z), z))
		b.WriteString("; FEATURE: Top surface\n")
		for rr := radius(z) - 0.4; rr > radius(z+h); rr -= 0.4 {
			b.WriteString(ring(100, 100, rr, z))
		}
	}
	return b.String()
}

func luma(p pixel) float64 { return 0.299*float64(p.r) + 0.587*float64(p.g) + 0.114*float64(p.b) }

func TestACurvedTopIsShadedAsOneSurfaceWithoutRings(t *testing.T) {
	interior, jumps := interiorJumps(t, renderedPNG(t, writeGCode(t, dome(15))), 12)
	if interior < 10000 {
		t.Fatalf("%d pixels inside the dome", interior)
	}
	if jumps > interior/200 {
		t.Errorf("%d steps in brightness over %d pixels: the layers show as rings", jumps, interior)
	}
}

func TestFramesShowThePrintGrowingAndTheRestFaint(t *testing.T) {
	path := writeGCode(t, bambuLike(40, "#FF0000;#0000FF"))
	info, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	f := RenderFrames(mustToolpath(t, path), info, RenderSize, FrameCount)
	if f == nil {
		t.Fatal("no frames")
	}
	if f.Size != RenderSize || f.TotalLayers != 40 || len(f.Layers) != FrameCount || f.Layers[len(f.Layers)-1] != 40 {
		t.Fatalf("size %d, %d layers, frames at %v", f.Size, f.TotalLayers, f.Layers)
	}
	for i := 1; i < len(f.Layers); i++ {
		if f.Layers[i] <= f.Layers[i-1] {
			t.Fatalf("frames at %v: not rising", f.Layers)
		}
	}
	img, err := png.Decode(bytes.NewReader(f.PNG))
	if err != nil {
		t.Fatal(err)
	}
	n := img.(*image.NRGBA)
	if n.Rect.Dx() != RenderSize || n.Rect.Dy() != RenderSize*len(f.Layers) {
		t.Fatalf("strip %v", n.Rect)
	}
	solid := make([]int, len(f.Layers))
	faint := make([]int, len(f.Layers))
	for i := range f.Layers {
		for y := i * RenderSize; y < (i+1)*RenderSize; y++ {
			for x := 0; x < RenderSize; x++ {
				switch n.Pix[y*n.Stride+4*x+3] {
				case 255:
					solid[i]++
				case ghostAlpha:
					faint[i]++
				}
			}
		}
	}
	last := len(f.Layers) - 1
	if faint[last] != 0 || solid[0] == 0 || faint[0] == 0 {
		t.Fatalf("first frame %d solid, %d faint; last %d faint", solid[0], faint[0], faint[last])
	}
	if solid[0] >= solid[last]/2 || faint[0] <= faint[last/2] {
		t.Errorf("solid %v, faint %v: the print does not grow", solid, faint)
	}
	whole := opaquePixels(t, RenderPNG(mustToolpath(t, path), info, RenderSize, "iso"))
	if solid[last] != len(whole) {
		t.Errorf("the last frame draws %d pixels, the whole print %d", solid[last], len(whole))
	}
}

func TestFramesNeedLayerMarks(t *testing.T) {
	text := "M83\nG90\n; FEATURE: Outer wall\n" + ring(100, 100, 10, 0.2) + ring(100, 100, 10, 0.4)
	path := writeGCode(t, text)
	if f := RenderFrames(mustToolpath(t, path), Info{}, RenderSize, FrameCount); f != nil {
		t.Errorf("frames at %v from a file without layers", f.Layers)
	}
}

func BenchmarkRenderPNG(b *testing.B) {
	path := fixturePath("bambu_studio_full_small.gcode")
	info, _ := Parse(path)
	tp, err := ReadToolpath(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if RenderPNG(tp, info, RenderSize, "iso") == nil {
			b.Fatal("nothing drawn")
		}
	}
}

func BenchmarkRenderFrames(b *testing.B) {
	path := fixturePath("bambu_studio_full_small.gcode")
	info, _ := Parse(path)
	tp, err := ReadToolpath(path)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if RenderFrames(tp, info, RenderSize, FrameCount) == nil {
			b.Fatal("nothing drawn")
		}
	}
}

// interiorJumps counts the steps in brightness between neighbouring pixels
// at least 4 pixels inside the drawing, and those pixels.
func interiorJumps(t *testing.T, data []byte, step float64) (interior, jumps int) {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	n := img.(*image.NRGBA)
	at := func(x, y int) (pixel, bool) {
		o := y*n.Stride + 4*x
		return pixel{x, y, int(n.Pix[o]), int(n.Pix[o+1]), int(n.Pix[o+2])}, n.Pix[o+3] == 255
	}
	inside := func(x, y int) bool {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				if _, ok := at(x+dx, y+dy); !ok {
					return false
				}
			}
		}
		return true
	}
	for y := 4; y < n.Rect.Dy()-4; y++ {
		for x := 4; x < n.Rect.Dx()-4; x++ {
			if !inside(x, y) {
				continue
			}
			interior++
			p, _ := at(x, y)
			for _, q := range [][2]int{{x + 1, y}, {x, y + 1}} {
				if o, _ := at(q[0], q[1]); math.Abs(luma(p)-luma(o)) > step {
					jumps++
				}
			}
		}
	}
	return interior, jumps
}

// Every pixel a line covers takes the depth of the wall through the line
// at its own centre, so along a row a line's depth changes evenly. Taking
// the line's depth at each step for the whole block it stamps made a
// staircase, which the light showed as stripes on a shallow surface.
func TestALinesDepthChangesEvenlyAlongARow(t *testing.T) {
	// A line almost across the picture (x - y grows, x + y barely), in 20
	// segments, and a frame for the fit.
	text := "M83\nG90\n; CHANGE_LAYER\n; FEATURE: Outer wall\nG1 X30 Y60 Z1\n"
	for i := 1; i <= 20; i++ {
		text += fmt.Sprintf("G1 X%.2f Y%.2f E0.1\n", 30+1.5*float64(i), 60-1.4*float64(i))
	}
	text += "G1 X30 Y60 E1\nG1 X30 Y40 E1\n"
	tp := mustToolpath(t, writeGCode(t, text))
	ranges := drawable(tp)
	l := newLayout(tp, ranges, RenderSize, "iso")
	c := newCanvas(RenderSize)
	c.reset()
	c.drawRange(tp, [2]int{0, 20}, l, -1, 0)
	checked := 0
	for y := range RenderSize {
		for x := 1; x+1 < RenderSize; x++ {
			o := y*RenderSize + x
			if c.tool[o] < 0 || c.tool[o-1] < 0 || c.tool[o+1] < 0 {
				continue
			}
			checked++
			if d2 := c.depth[o-1] - 2*c.depth[o] + c.depth[o+1]; math.Abs(float64(d2)) > 1e-3 {
				t.Fatalf("depth at (%d, %d) bends by %.4f mm", x, y, d2)
			}
		}
	}
	if checked < 200 {
		t.Fatalf("%d pixels checked", checked)
	}
}

// Infill is drawn below the cut of a growth frame, and never in the whole
// print, whose top hides it.
func TestInfillShowsBelowTheCutOnly(t *testing.T) {
	tp := mustToolpath(t, writeGCode(t, bambuLike(40, "#FF0000;#0000FF")))
	ranges := drawable(tp)
	l := newLayout(tp, ranges, RenderSize, "iso")
	c := newCanvas(RenderSize)
	count := func() (n int) {
		for i, in := range c.inner {
			if in && c.tool[i] >= 0 {
				n++
			}
		}
		return n
	}
	_, cuts := frameLayers(tp, FrameCount)
	cut := cuts[len(cuts)/2]
	c.reset()
	c.draw(tp, ranges, l, cut, cut)
	if count() == 0 {
		t.Error("no infill at the cut")
	}
	for i, in := range c.inner {
		if in && c.ghost[i] {
			t.Fatal("infill above the cut")
		}
	}
	c.reset()
	c.draw(tp, ranges, l, -1, 0)
	if n := count(); n != 0 {
		t.Errorf("%d infill pixels in the whole print", n)
	}
}
