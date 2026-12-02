package gcode

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/png"
	"math"
	"sort"
	"strconv"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// The drawing is the extrusion moves seen from the front right and above
// (a 2:1 dimetric view: u = x - y, v = (x + y) / 2 - z), each in its
// filament's colour. Drawing moves in file order is a correct painter's
// order for that view.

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
			total += bounds[i+1] - bounds[i]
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

func firstOfEach(ranges [][2]int) []int {
	out := make([]int, 0, len(ranges))
	at := 0
	for _, r := range ranges {
		out = append(out, at)
		at += r[1] - r[0]
	}
	return out
}

// RenderPNG draws the toolpath as a size × size RGBA PNG on a transparent
// background, fitted with a margin, in the dimetric view ("iso") or from
// straight above ("top"). nil when there is too little to draw.
func RenderPNG(tp *Toolpath, info Info, size int, view string) []byte {
	ranges := segmentsToDraw(tp)
	total := 0
	for _, r := range ranges {
		total += r[1] - r[0]
	}
	if total < renderMinSegments {
		return nil
	}
	iso := view == "iso"
	// Project once, keeping the bounds. proj and zs are float32 as Python's
	// array("f"); the bounds use the projection before that rounding.
	proj := make([]float32, 0, 4*total)
	zs := make([]float32, 0, total)
	order := make([]int, 0, total)
	umin, vmin, zmin := math.Inf(1), math.Inf(1), math.Inf(1)
	umax, vmax, zmax := math.Inf(-1), math.Inf(-1), math.Inf(-1)
	for _, r := range ranges {
		for k := r[0]; k < r[1]; k++ {
			x0, y0 := float64(tp.Seg[5*k]), float64(tp.Seg[5*k+1])
			x1, y1, z := float64(tp.Seg[5*k+2]), float64(tp.Seg[5*k+3]), float64(tp.Seg[5*k+4])
			var u0, v0, u1, v1 float64
			if iso {
				u0, v0, u1, v1 = x0-y0, (x0+y0)/2-z, x1-y1, (x1+y1)/2-z
			} else {
				u0, v0, u1, v1 = x0, -y0, x1, -y1
			}
			proj = append(proj, float32(u0), float32(v0), float32(u1), float32(v1))
			zs = append(zs, float32(z))
			order = append(order, k)
			umin, umax = min(umin, u0, u1), max(umax, u0, u1)
			vmin, vmax = min(vmin, v0, v1), max(vmax, v0, v1)
			zmin, zmax = min(zmin, z), max(zmax, z)
		}
	}
	span := max(umax-umin, vmax-vmin, 1.0)
	width := max(1, min(8, int(math.RoundToEven(0.5*float64(size-16)/span)))) // a line is about half a mm wide
	margin := 6 + width
	inner := float64(size - 2*margin)
	scale := inner / span
	// Every product that is then added or subtracted is wrapped in float64():
	// the Go spec lets a compiler fuse x*y + z into one rounding (arm64 and
	// amd64 v3 do) unless the product is explicitly converted, and Python
	// rounds the product and the sum separately.
	ox := float64(margin) + (inner-float64((umax-umin)*scale))/2 - float64(umin*scale) - float64(width/2)
	oy := float64(margin) + (inner-float64((vmax-vmin)*scale))/2 - float64(vmin*scale) - float64(width/2)
	zr := zmax - zmin
	if zr == 0 {
		zr = 1.0
	}
	// A wall line is drawn tall enough to reach the drawn layer below it,
	// so a thinned print still reads as solid.
	tall := width
	if iso {
		set := map[float64]bool{}
		var firsts []float64
		for _, i := range firstOfEach(ranges) {
			z := pyfmt.Round(float64(zs[i]), 3)
			if !set[z] {
				set[z] = true
				firsts = append(firsts, z)
			}
		}
		sort.Float64s(firsts)
		var gaps []float64
		for i := 0; i+1 < len(firsts); i++ {
			if firsts[i+1] > firsts[i] {
				gaps = append(gaps, firsts[i+1]-firsts[i])
			}
		}
		sort.Float64s(gaps)
		if len(gaps) > 0 {
			tall = max(width, min(4*width, int(math.Ceil(gaps[len(gaps)/2]*scale))))
		}
	}
	colours := toolColours(info)
	const lx, ly = -0.287, 0.958 // light from the upper left of the picture
	cache := map[[2]int][]byte{}
	row := size * 4
	buf := make([]byte, size*row)
	hi, vhi := size-width, size-tall
	for idx, k := range order {
		u0, v0 := float64(proj[4*idx]), float64(proj[4*idx+1])
		u1, v1 := float64(proj[4*idx+2]), float64(proj[4*idx+3])
		tool, cls := int(tp.Meta[2*k]), tp.Meta[2*k+1]
		light := 1.0
		if cls == classWall {
			if iso {
				dx := float64(tp.Seg[5*k+2]) - float64(tp.Seg[5*k])
				dy := float64(tp.Seg[5*k+3]) - float64(tp.Seg[5*k+1])
				length := math.Hypot(dx, dy)
				if length == 0 {
					length = 1.0
				}
				nx, ny := dy/length, -dx/length
				if nx+ny < 0 { // the face turned towards the viewer
					nx, ny = -nx, -ny
				}
				light = 0.55 + float64(0.4*max(0.0, float64(nx*lx)+float64(ny*ly)))
			} else {
				light = 0.8
			}
		}
		light *= 0.78 + 0.22*(float64(zs[idx])-zmin)/zr // higher is lighter
		level := min(renderShades-1, int(light*renderShades))
		key := [2]int{tool, level}
		pix, ok := cache[key]
		if !ok {
			f := (float64(level) + 0.5) / renderShades
			c := colours[tool]
			one := []byte{byte(int(float64(c[0]) * f)), byte(int(float64(c[1]) * f)), byte(int(float64(c[2]) * f)), 255}
			pix = bytes.Repeat(one, width)
			cache[key] = pix
		}
		px0, py0 := float64(u0*scale)+ox, float64(v0*scale)+oy
		ddx, ddy := (u1-u0)*scale, (v1-v0)*scale
		steps := int(max(math.Abs(ddx), math.Abs(ddy))) + 1
		sx, sy := ddx/float64(steps), ddy/float64(steps)
		for s := 0; s <= steps; s++ {
			xi := min(max(int(px0+float64(sx*float64(s))), 0), hi)
			yi := min(max(int(py0+float64(sy*float64(s))), 0), vhi)
			o := yi*row + xi*4
			for range tall {
				copy(buf[o:o+4*width], pix)
				o += row
			}
		}
	}
	img := &image.NRGBA{Pix: buf, Stride: row, Rect: image.Rect(0, 0, size, size)}
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&out, img); err != nil {
		return nil
	}
	return out.Bytes()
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
