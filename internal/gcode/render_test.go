package gcode

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"image"
	"image/png"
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
		drawn += r[1] - r[0]
		if r[1]-r[0] != 24 {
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

// The pixels are what Python draws, to the last bit. The hashes are the
// SHA-256 of the decoded RGBA bytes of Python 1.6.12's rendered_preview on
// the fixture, one per view. A compiler that fuses x*y + z into one rounding
// (arm64, GOAMD64=v3) moves pixels, so this fails if a float64() guard in
// render.go goes missing.
func TestThePixelsMatchPythonsOnTheFixture(t *testing.T) {
	path := fixturePath("bambu_studio_full_small.gcode")
	info, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	tp := mustToolpath(t, path)
	for view, want := range map[string]string{
		"iso": "6f46bc8ad7c72d046bd6ac9628259c9a465ca07283a0b25858417583dc549dbe",
		"top": "ca8a29ff853da759445898d3cb6c5520d415bb1aabb79f5d7f2767ce1a1d1f3a",
	} {
		img, err := png.Decode(bytes.NewReader(RenderPNG(tp, info, RenderSize, view)))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(img.(*image.NRGBA).Pix)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s view: pixels hash %s, Python's %s", view, got, want)
		}
	}
}
