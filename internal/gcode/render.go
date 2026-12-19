package gcode

import (
	"encoding/base64"
	"math"
	"sort"
	"strconv"

	"github.com/layerdeck/cli/internal/logx"
)

// The drawing is the extrusion moves seen from the front right and above
// (a 2:1 dimetric view: u = x - y, v = (x + y) / 2 - z), each in its
// filament's colour. Each pixel keeps the nearest line drawn on it (a depth
// buffer), and is lit by the surface normal taken from the smoothed depth,
// so a wall, a top surface and the terraces of a curved top all share one
// light and read as one surface.

const (
	RenderSize        = 256
	renderMinSegments = 20 // fewer draws nothing: a cut or a test file, not a print
	renderShades      = 32
)

var renderFallbackRGB = [3]int{0x9A, 0x9A, 0x9A} // a filament with no colour in the file

func hexRGB(value string) ([3]int, bool) {
	v := NormaliseColour(value)
	if !colourRE.MatchString(v) {
		return [3]int{}, false
	}
	var rgb [3]int
	for k := 0; k < 3; k++ {
		n, _ := strconv.ParseUint(v[1+2*k:3+2*k], 16, 8)
		rgb[k] = int(n)
	}
	return rgb, true
}

// toolColours is each tool's filament_colour, else its extruder_colour,
// else grey. Never guessed from a name.
func toolColours(info Info) [256][3]int {
	var out [256][3]int
	for i := range out {
		if rgb, ok := hexRGB(at(info.FilamentColour, i)); ok {
			out[i] = rgb
		} else if rgb, ok := hexRGB(at(info.ExtruderColour, i)); ok {
			out[i] = rgb
		} else {
			out[i] = renderFallbackRGB
		}
	}
	return out
}

// outerIn is how many of the segments [lo, hi) are drawn in the whole
// print: all but the infill.
func outerIn(tp *Toolpath, lo, hi int) int {
	n := 0
	for k := lo; k < hi; k++ {
		if tp.Meta[2*k+1] != classInner {
			n++
		}
	}
	return n
}

// segmentsToDraw is the [start, end) segment ranges to draw: everything
// from the first layer change on, a layer to a range, thinned to about
// RenderMaxSegments by keeping every k-th range, the last, and every one
// with a flat surface in it. A file without layer marks is drawn whole, in
// ranges of 1000 segments.
func segmentsToDraw(tp *Toolpath) [][2]int {
	n := tp.Len()
	seen := map[int]bool{}
	var starts []int
	for _, s := range tp.Layers {
		if s < n && !seen[s] {
			seen[s] = true
			starts = append(starts, s)
		}
	}
	sort.Ints(starts)
	if len(starts) == 0 {
		for s := 0; s < n; s += 1000 {
			starts = append(starts, s)
		}
	}
	bounds := append(starts, n)
	var ranges [][2]int
	total := 0
	for i := 0; i+1 < len(bounds); i++ {
		if bounds[i+1] > bounds[i] {
			ranges = append(ranges, [2]int{bounds[i], bounds[i+1]})
			total += outerIn(tp, bounds[i], bounds[i+1])
		}
	}
	if total <= RenderMaxSegments {
		return ranges
	}
	stride := int(math.Ceil(float64(total) / float64(RenderMaxSegments)))
	last := len(ranges) - 1
	var out [][2]int
	for k, r := range ranges {
		flat := false
		for i := r[0]; i < r[1] && !flat; i++ {
			flat = tp.Meta[2*i+1] == classFlat
		}
		if k%stride == 0 || k == last || flat {
			out = append(out, r)
		}
	}
	return out
}

// RenderedPreview is the preview drawn from the toolpath, or nil when
// nothing is drawn. It never fails.
func RenderedPreview(path string, info Info, view string) (p *Preview) {
	defer func() {
		if r := recover(); r != nil {
			logx.Errorf("drawing a preview from the toolpath failed; the print is recorded without it: %v", r)
			p = nil
		}
	}()
	tp, err := ReadToolpath(path)
	if err != nil {
		logx.Errorf("drawing a preview from the toolpath failed; the print is recorded without it: %v", err)
		return nil
	}
	data := RenderPNG(tp, info, RenderSize, view)
	if data == nil || len(data) > MaxPreviewBytes {
		return nil
	}
	return &Preview{ContentType: "image/png", DataB64: base64.StdEncoding.EncodeToString(data), Kind: "rendered"}
}
