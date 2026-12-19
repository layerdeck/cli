package parity

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

func pngB64(t *testing.T, img image.Image, level png.CompressionLevel) string {
	t.Helper()
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: level}).Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes())
}

func square(changed int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 16, 16))
	for i := 0; i < 256; i++ {
		c := color.NRGBA{200, 10, 10, 255}
		if i < changed {
			c = color.NRGBA{10, 10, 200, 255}
		}
		img.Set(i%16, i/16, c)
	}
	return img
}

// doc is a body with one layer profile ending at grams (JSON text) and a
// drawn preview.
func doc(previewB64, grams string) []byte {
	return []byte(`{"source":"script","consumptions":[{"slot":0,"layer_g":[0.0,` + grams + `]}],` +
		`"preview":{"content_type":"image/png","data_b64":"` + previewB64 + `","kind":"rendered"}}`)
}

func TestTheSamePixelsInOtherBytesAreNoDifference(t *testing.T) {
	a := pngB64(t, square(0), png.BestCompression)
	b := pngB64(t, square(0), png.NoCompression)
	if a == b {
		t.Fatal("the two encodings should differ in bytes")
	}
	diffs, err := Diff(doc(a, "1.0"), doc(b, "1.0"), 0.01)
	if err != nil || len(diffs) != 0 {
		t.Errorf("diffs %v, %v", diffs, err)
	}
}

func TestPythonsFloatFormIsCompared(t *testing.T) {
	a := pngB64(t, square(0), png.DefaultCompression)
	for _, got := range []string{"1", "1.01"} {
		diffs, _ := Diff(doc(a, "1.0"), doc(a, got), 0.01)
		if len(diffs) != 1 || !strings.HasPrefix(diffs[0], "$.consumptions[0].layer_g[1]: want 1.0, got "+got) {
			t.Errorf("1.0 against %s: diffs %v", got, diffs)
		}
	}
}

func TestKeyOrderAndEscapesAreDifferences(t *testing.T) {
	for _, c := range [][2]string{
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`},
		{`{"a":"\u00e9"}`, `{"a":"é"}`},
		{`{"a":1}`, `{"a": 1}`},
	} {
		diffs, err := Diff([]byte(c[0]), []byte(c[1]), 0)
		if err != nil || len(diffs) != 1 || !strings.HasPrefix(diffs[0], "bytes differ at offset") {
			t.Errorf("%s against %s: diffs %v, %v", c[0], c[1], diffs, err)
		}
	}
}

// sparse is a 256x256 transparent image with a drawing of n opaque pixels
// (rows of 100, starting at (10, 10)), moved right by shift pixels, and the
// first flip pixels of the drawing in another colour.
func sparse(n, shift, flip int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, 256, 256))
	for i := 0; i < n; i++ {
		c := color.NRGBA{200, 10, 10, 255}
		if i < flip {
			c = color.NRGBA{10, 10, 200, 255}
		}
		img.Set(10+shift+i%100, 10+i/100, c)
	}
	return img
}

func TestADrawnPreviewMayCoverAFewPixelsMoreOrLess(t *testing.T) {
	// The budget is a share of the reference's drawn pixels, not of the
	// whole image: 300 drawn pixels of 65,536 allow 3 to differ at 1%.
	want := doc(pngB64(t, sparse(300, 0, 0), png.DefaultCompression), "1.0")
	for _, c := range []struct {
		name string
		got  *image.NRGBA
		fail bool
	}{
		{"the same drawing", sparse(300, 0, 0), false},
		{"every pixel in another colour", sparse(300, 0, 300), false},
		{"3 pixels more", sparse(303, 0, 0), false},
		{"3 pixels fewer", sparse(297, 0, 0), false},
		{"4 pixels more", sparse(304, 0, 0), true},
		{"a blank image", sparse(0, 0, 0), true},
		{"the drawing moved by 1 pixel", sparse(300, 1, 0), true},
		{"the drawing moved by 50 pixels", sparse(300, 50, 0), true},
	} {
		diffs, err := Diff(want, doc(pngB64(t, c.got, png.DefaultCompression), "1.0"), 0.01)
		if err != nil || (len(diffs) != 0) != c.fail {
			t.Errorf("%s: failing is %v, diffs %v, %v", c.name, c.fail, diffs, err)
		}
	}
}

func TestABlankReferenceAllowsNoDifferentPixel(t *testing.T) {
	blank := doc(pngB64(t, sparse(0, 0, 0), png.DefaultCompression), "1.0")
	drawn := doc(pngB64(t, sparse(1, 0, 0), png.DefaultCompression), "1.0")
	if diffs, _ := Diff(blank, drawn, 0.01); len(diffs) != 1 {
		t.Errorf("a pixel against a blank reference: diffs %v", diffs)
	}
}

func TestAMissingOrExtraKeyIsADifference(t *testing.T) {
	diffs, _ := Diff([]byte(`{"a":1,"b":2}`), []byte(`{"a":1,"c":2}`), 0)
	if len(diffs) != 2 {
		t.Errorf("diffs %v", diffs)
	}
}

func TestAThumbnailIsComparedByteForByte(t *testing.T) {
	w := []byte(`{"preview":{"kind":"thumbnail","data_b64":"AAAA"}}`)
	g := []byte(`{"preview":{"kind":"thumbnail","data_b64":"AAAB"}}`)
	if diffs, _ := Diff(w, g, 1); len(diffs) != 1 {
		t.Errorf("diffs %v", diffs)
	}
}
