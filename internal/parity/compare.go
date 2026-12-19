// Package parity compares the Go client's output with the Python
// reference's byte for byte: the bytes are what the API receives and what
// FitBody measures against the cap, so 1 for 1.0 or é for é is a
// difference. The one exception is a drawn preview ("kind": "rendered"):
// the Go client shades it its own way (a depth buffer lit by the surface's
// normal, where Python lights each line by its feature), so its data_b64 is
// compared by what it covers: the same object in the same place, a few
// pixels apart at most.
package parity

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"sort"
)

// drawnPreview stands in for a drawn preview's data_b64 in the byte
// comparison, once its pixels have been compared.
const drawnPreview = `"(drawn preview)"`

// Diff lists how got differs from want, two JSON documents that must be
// the same bytes once a drawn preview's data_b64 is set aside. That
// preview is compared by coverage. pixelBudget is the share of the
// reference's drawn pixels that may be drawn in one and not the other: a
// drawn pixel is one that is not the colour of the pixel (0, 0), the
// background (the renderer leaves a margin, so that corner is never drawn
// on). Colours are not compared. It is not a share of the whole image,
// which a sparse drawing is smaller than. A blank image, or a drawing moved
// by a pixel, fails. A difference names its JSON path
// when the values differ, and the byte offset when only the bytes do (key
// order, escapes, spacing).
func Diff(want, got []byte, pixelBudget float64) ([]string, error) {
	w, err := decode(want)
	if err != nil {
		return nil, fmt.Errorf("the reference is not JSON: %w", err)
	}
	g, err := decode(got)
	if err != nil {
		return nil, fmt.Errorf("the Go output is not JSON: %w", err)
	}
	var out []string
	if wp, gp := renderedData(w), renderedData(g); wp != "" && gp != "" {
		comparePixels("$.preview.data_b64", wp, gp, pixelBudget, &out)
		want = bytes.Replace(want, []byte(`"`+wp+`"`), []byte(drawnPreview), 1)
		got = bytes.Replace(got, []byte(`"`+gp+`"`), []byte(drawnPreview), 1)
		if w, err = decode(want); err != nil {
			return nil, err
		}
		if g, err = decode(got); err != nil {
			return nil, err
		}
	}
	if bytes.Equal(want, got) {
		return out, nil
	}
	before := len(out)
	walk("$", w, g, &out)
	if len(out) == before {
		out = append(out, firstDifference(want, got))
	}
	return out, nil
}

// decode keeps numbers as their text, so 1.0 and 1 differ.
func decode(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

// renderedData is the data_b64 of a top-level drawn preview, or "".
func renderedData(doc any) string {
	m, _ := doc.(map[string]any)
	p, _ := m["preview"].(map[string]any)
	if p["kind"] != "rendered" {
		return ""
	}
	s, _ := p["data_b64"].(string)
	return s
}

func firstDifference(want, got []byte) string {
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	around := func(b []byte) string {
		return string(b[max(0, i-30):min(len(b), i+30)])
	}
	return fmt.Sprintf("bytes differ at offset %d: want %q, got %q", i, around(want), around(got))
}

func show(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	if len(raw) > 80 {
		return string(raw[:77]) + "..."
	}
	return string(raw)
}

func walk(path string, w, g any, out *[]string) {
	switch wv := w.(type) {
	case map[string]any:
		gv, ok := g.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: want an object, got %s", path, show(g)))
			return
		}
		keys := map[string]bool{}
		for k := range wv {
			keys[k] = true
		}
		for k := range gv {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			p := path + "." + k
			wx, inW := wv[k]
			gx, inG := gv[k]
			switch {
			case !inG:
				*out = append(*out, fmt.Sprintf("%s: missing, the reference has %s", p, show(wx)))
			case !inW:
				*out = append(*out, fmt.Sprintf("%s: not in the reference, Go has %s", p, show(gx)))
			default:
				walk(p, wx, gx, out)
			}
		}
	case []any:
		gv, ok := g.([]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: want a list, got %s", path, show(g)))
			return
		}
		if len(wv) != len(gv) {
			*out = append(*out, fmt.Sprintf("%s: want %d items, got %d", path, len(wv), len(gv)))
			return
		}
		for i := range wv {
			walk(fmt.Sprintf("%s[%d]", path, i), wv[i], gv[i], out)
		}
	default:
		if w != g {
			*out = append(*out, fmt.Sprintf("%s: want %s, got %s", path, show(w), show(g)))
		}
	}
}

func decodePNG(s string) (*image.NRGBA, error) {
	if s == "" {
		return nil, errors.New("no data")
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	n := image.NewNRGBA(img.Bounds())
	draw.Draw(n, n.Bounds(), img, img.Bounds().Min, draw.Src)
	return n, nil
}

func comparePixels(path, w, g string, budget float64, out *[]string) {
	wi, errW := decodePNG(w)
	gi, errG := decodePNG(g)
	if errW != nil || errG != nil {
		*out = append(*out, fmt.Sprintf("%s: not a PNG (reference: %v, Go: %v)", path, errW, errG))
		return
	}
	if wi.Bounds() != gi.Bounds() {
		*out = append(*out, fmt.Sprintf("%s: %v pixels, Go draws %v", path, wi.Bounds().Size(), gi.Bounds().Size()))
		return
	}
	wb, gb := wi.Pix[0:4:4], gi.Pix[0:4:4]
	differ, drawn := 0, 0
	for i := 0; i < len(wi.Pix); i += 4 {
		w := !bytes.Equal(wi.Pix[i:i+4], wb)
		if w {
			drawn++
		}
		if w != !bytes.Equal(gi.Pix[i:i+4], gb) {
			differ++
		}
	}
	if float64(differ) > budget*float64(drawn) {
		*out = append(*out, fmt.Sprintf("%s: %d pixels drawn in one and not the other, over %.1f%% of the %d the reference draws", path, differ, budget*100, drawn))
	}
}
