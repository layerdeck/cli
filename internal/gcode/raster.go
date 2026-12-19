package gcode

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"sort"

	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

const (
	// FrameCount is how many frames RenderFrames draws at most: the print
	// cut at evenly spaced layers, the last one whole.
	FrameCount = 20
	// MaxFramesBytes is the largest frame strip sent; the server refuses a
	// larger one.
	MaxFramesBytes = 512 * 1024
	// ghostAlpha is the opacity of what is not printed yet in a frame.
	ghostAlpha = 72
	// The light, in the picture's frame: right, down, towards the viewer.
	lightS, lightT, lightD = -0.45, -0.55, 0.70
	ambient, diffuse       = 0.30, 0.75
	// Infill: lit innerTop at the cut, innerBottom innerFadeMM below it, a
	// pixel on its outline innerEdge times that.
	innerTop, innerBottom, innerEdge = 0.95, 0.40, 0.70
	innerFadeMM                      = 3.0
)

// projection is a view: where a point lands in the picture (u, v, in mm)
// and how near the viewer it is (d). kU, kV and kD turn u, v and d into
// distances along the picture's orthonormal axes, for the normals.
type projection struct {
	iso        bool
	kU, kV, kD float64
}

func newProjection(view string) projection {
	if view == "iso" {
		return projection{iso: true, kU: math.Sqrt2, kV: math.Sqrt(1.5), kD: math.Sqrt(3)}
	}
	return projection{kU: 1, kV: 1, kD: 1}
}

func (p projection) at(x, y, z float64) (u, v, d float64) {
	if p.iso {
		return x - y, (x+y)/2 - z, x + y + z
	}
	return x, -y, z
}

// canvas is the depth buffer one picture is drawn into. tool is -1 where
// nothing is drawn. A ghost pixel is one of what is not printed yet. An
// inner pixel is infill, at height z.
type canvas struct {
	size  int
	depth []float32
	tool  []int16
	ghost []bool
	inner []bool
	z     []float32
	// work buffers of the smoothing
	smooth, tmp []float32
}

func newCanvas(size int) *canvas {
	n := size * size
	return &canvas{size: size, depth: make([]float32, n), tool: make([]int16, n), ghost: make([]bool, n),
		inner: make([]bool, n), z: make([]float32, n), smooth: make([]float32, n), tmp: make([]float32, n)}
}

func (c *canvas) reset() {
	for i := range c.tool {
		c.tool[i] = -1
		c.ghost[i] = false
		c.inner[i] = false
	}
}

// layout is where the drawing goes in the picture: the same fit as the
// first renderer, so a picture keeps its framing.
type layout struct {
	proj             projection
	scale, ox, oy    float64
	width, tall, rad int
	// jump is the least depth difference between neighbouring pixels that
	// is one surface in front of another, not one surface.
	jump float32
	// innerBias is how much further back infill is drawn than it is.
	innerBias float64
}

func newLayout(tp *Toolpath, ranges [][2]int, size int, view string) layout {
	p := newProjection(view)
	umin, vmin := math.Inf(1), math.Inf(1)
	umax, vmax := math.Inf(-1), math.Inf(-1)
	for _, r := range ranges {
		for k := r[0]; k < r[1]; k++ {
			if tp.Meta[2*k+1] == classInner {
				continue
			}
			z := float64(tp.Seg[5*k+4])
			u0, v0, _ := p.at(float64(tp.Seg[5*k]), float64(tp.Seg[5*k+1]), z)
			u1, v1, _ := p.at(float64(tp.Seg[5*k+2]), float64(tp.Seg[5*k+3]), z)
			umin, umax = min(umin, u0, u1), max(umax, u0, u1)
			vmin, vmax = min(vmin, v0, v1), max(vmax, v0, v1)
		}
	}
	span := max(umax-umin, vmax-vmin, 1.0)
	width := max(1, min(8, int(math.RoundToEven(0.5*float64(size-16)/span)))) // a line is about half a mm wide
	margin := 6 + width
	inner := float64(size - 2*margin)
	scale := inner / span
	l := layout{proj: p, scale: scale, width: width, tall: width}
	l.ox = float64(margin) + (inner-(umax-umin)*scale)/2 - umin*scale - float64(width/2)
	l.oy = float64(margin) + (inner-(vmax-vmin)*scale)/2 - vmin*scale - float64(width/2)
	if p.iso {
		// A wall line is drawn tall enough to reach the drawn layer below
		// it, so a thinned print still reads as solid.
		set := map[float64]bool{}
		var firsts []float64
		for _, r := range ranges {
			z := pyfmt.Round(float64(tp.Seg[5*r[0]+4]), 3)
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
			l.tall = max(width, min(4*width, int(math.Ceil(gaps[len(gaps)/2]*scale))))
		}
	}
	// Two box blurs two layers' height wide hide the terraces between
	// layers; the blur stops at an edge (jump), so edges stay sharp.
	l.rad = max(2, (3*l.tall+2)/4)
	// A surface seen almost edge on moves a few pixels' worth of depth from
	// one pixel to the next; anything more is an edge.
	l.jump = float32(4 / l.scale * float64(l.tall))
	l.innerBias = 2 / l.scale * float64(l.tall)
	return l
}

// draw puts the segments of ranges into c; those from index cut on are the
// ghost (cut < 0: none is). Infill is drawn only before innerTo: inside a
// print cut short it shows, as the walls of a grid; in a whole print the
// top surfaces hide it.
func (c *canvas) draw(tp *Toolpath, ranges [][2]int, l layout, cut, innerTo int) {
	for _, r := range ranges {
		c.drawRange(tp, r, l, cut, innerTo)
	}
}

// drawRange draws the segments [r[0], r[1]). Each pixel's depth is that of the surface through the line at
// the pixel's centre: a wall goes down from the line, a flat line (a top,
// a bridge, infill) lies in its layer's plane. Taking the line's own depth
// for every pixel it covers instead shows the rounding to whole pixels as
// stripes.
func (c *canvas) drawRange(tp *Toolpath, r [2]int, l layout, cut, innerTo int) {
	size := c.size
	// Every line is drawn as a wall: one row lower is 1/scale mm lower, so
	// d = x + y + z falls by that much.
	rowStep := 0.0
	if l.proj.iso {
		rowStep = -1 / l.scale
	}
	for k := r[0]; k < r[1]; k++ {
		cls := tp.Meta[2*k+1]
		if cls == classInner && k >= innerTo {
			continue
		}
		ghost := cut >= 0 && k >= cut
		tool := int16(tp.Meta[2*k])
		inner := cls == classInner
		rows, wide := l.tall, l.width
		hi, vhi := size-wide, size-rows
		// Infill counts as further back than it is: a line just under a top
		// surface, a little nearer, would otherwise beat the end of a top
		// line's wall.
		bias := 0.0
		if inner {
			bias = l.innerBias
		}
		z := float64(tp.Seg[5*k+4])
		u0, v0, d0 := l.proj.at(float64(tp.Seg[5*k]), float64(tp.Seg[5*k+1]), z)
		u1, v1, d1 := l.proj.at(float64(tp.Seg[5*k+2]), float64(tp.Seg[5*k+3]), z)
		px0, py0 := u0*l.scale+l.ox, v0*l.scale+l.oy
		ddx, ddy := (u1-u0)*l.scale, (v1-v0)*l.scale
		byX := math.Abs(ddx) >= math.Abs(ddy) && ddx != 0
		steps := int(max(math.Abs(ddx), math.Abs(ddy))) + 1
		for s := 0; s <= steps; s++ {
			f := float64(s) / float64(steps)
			xi := min(max(int(px0+ddx*f), 0), hi)
			yi := min(max(int(py0+ddy*f), 0), vhi)
			for dx := range wide {
				// where along the line this column is
				t := f
				if byX {
					// past an end, the wall carries on as the line did: no
					// flat spot at a joint
					t = min(max((float64(xi+dx)+0.5-float64(l.width)/2-px0)/ddx, -1), 2)
				}
				lineY := py0 + ddy*t + float64(l.width)/2
				d := d0 + (d1-d0)*t
				o := yi*size + xi + dx
				for dy := range rows {
					pd := float32(d + (float64(yi+dy)+0.5-lineY)*rowStep - bias)
					if c.tool[o] < 0 || (c.ghost[o] && !ghost) || (c.ghost[o] == ghost && pd >= c.depth[o]) {
						c.depth[o], c.tool[o], c.ghost[o], c.inner[o], c.z[o] = pd, tool, ghost, inner, float32(z)
					}
					o += size
				}
			}
		}
	}
}

// joined is true when neighbouring pixels o and q are one surface: both
// drawn, of the same kind (printed or ghost, infill or not), and without a jump in depth,
// which is one surface in front of another.
func (c *canvas) joined(o, q int, jump float32) bool {
	if c.tool[q] < 0 || c.ghost[q] != c.ghost[o] || c.inner[q] != c.inner[o] {
		return false
	}
	d := c.depth[q] - c.depth[o]
	return d < jump && d > -jump
}

// blur is a box blur of src into dst along rows or columns, each pixel
// averaged over the pixels within rad of it on its own surface (joined), so
// one surface never bends another.
func (c *canvas) blur(src, dst []float32, rad int, jump float32, rows bool) {
	size := c.size
	prefix := make([]float64, size+1)
	for line := range size {
		at := func(i int) int {
			if rows {
				return line*size + i
			}
			return i*size + line
		}
		for start := 0; start < size; {
			if c.tool[at(start)] < 0 {
				start++
				continue
			}
			end := start + 1 // the run of one surface is [start, end)
			for end < size && c.joined(at(end-1), at(end), jump) {
				end++
			}
			prefix[0] = 0
			for i := start; i < end; i++ {
				prefix[i-start+1] = prefix[i-start] + float64(src[at(i)])
			}
			for i := start; i < end; i++ {
				lo, hi := max(start, i-rad), min(end, i+rad+1)
				dst[at(i)] = float32((prefix[hi-start] - prefix[lo-start]) / float64(hi-lo))
			}
			start = end
		}
	}
}

// shade writes the lit picture into pix (size × size NRGBA, transparent
// where nothing is drawn). Infill is a lattice of thin lines, not a
// surface, so it is lit by its depth under the cut at zTop instead,
// fading downwards, and outlined where it meets anything else.
func (c *canvas) shade(pix []byte, l layout, colours *[256][3]int, zTop float32) {
	size := c.size
	copy(c.smooth, c.depth)
	for range 2 {
		c.blur(c.smooth, c.tmp, l.rad, l.jump, true)
		c.blur(c.tmp, c.smooth, l.rad, l.jump, false)
	}
	ll := math.Sqrt(lightS*lightS + lightT*lightT + lightD*lightD)
	ls, lt, ld := lightS/ll, lightT/ll, lightD/ll
	// a pixel's depth difference, as a slope along the picture's axes
	fs := l.scale * l.proj.kU / l.proj.kD
	ft := l.scale * l.proj.kV / l.proj.kD
	same := func(o, q int) bool { return c.joined(o, q, l.jump) }
	slope := func(o, back, fwd int, hasBack, hasFwd bool) float64 {
		b := hasBack && same(o, back)
		f := hasFwd && same(o, fwd)
		switch {
		case b && f:
			return float64(c.smooth[fwd]-c.smooth[back]) / 2
		case f:
			return float64(c.smooth[fwd] - c.smooth[o])
		case b:
			return float64(c.smooth[o] - c.smooth[back])
		}
		return 0
	}
	for i := range pix {
		pix[i] = 0
	}
	for y := range size {
		for x := range size {
			o := y*size + x
			if c.tool[o] < 0 {
				continue
			}
			var light float64
			if c.inner[o] {
				t := min(max(float64(zTop-c.z[o])/innerFadeMM, 0), 1)
				light = innerTop - (innerTop-innerBottom)*t
				if (x > 0 && !same(o, o-1)) || (x+1 < size && !same(o, o+1)) ||
					(y > 0 && !same(o, o-size)) || (y+1 < size && !same(o, o+size)) {
					light *= innerEdge
				}
			} else {
				gs := slope(o, o-1, o+1, x > 0, x+1 < size) * fs
				gt := slope(o, o-size, o+size, y > 0, y+1 < size) * ft
				n := math.Sqrt(gs*gs + gt*gt + 1)
				lam := max(0, (-gs*ls-gt*lt+ld)/n)
				light = ambient + diffuse*lam
			}
			col := colours[c.tool[o]]
			p := pix[4*o : 4*o+4 : 4*o+4]
			for k := range 3 {
				p[k] = byte(min(255, int(float64(col[k])*light)))
			}
			p[3] = 255
			if c.ghost[o] {
				p[3] = ghostAlpha
			}
		}
	}
}

func encodePNG(img *image.NRGBA) []byte {
	var out bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestCompression}).Encode(&out, img); err != nil {
		return nil
	}
	return out.Bytes()
}

// drawable is the ranges to draw, or nil when there is too little.
func drawable(tp *Toolpath) [][2]int {
	ranges := segmentsToDraw(tp)
	total := 0
	for _, r := range ranges {
		total += outerIn(tp, r[0], r[1])
	}
	if total < renderMinSegments {
		return nil
	}
	return ranges
}

// RenderPNG draws the toolpath as a size × size RGBA PNG on a transparent
// background, fitted with a margin, in the dimetric view ("iso") or from
// straight above ("top"). nil when there is too little to draw.
func RenderPNG(tp *Toolpath, info Info, size int, view string) []byte {
	ranges := drawable(tp)
	if ranges == nil {
		return nil
	}
	l := newLayout(tp, ranges, size, view)
	c := newCanvas(size)
	c.reset()
	c.draw(tp, ranges, l, -1, 0)
	colours := toolColours(info)
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	c.shade(img.Pix, l, &colours, 0)
	return encodePNG(img)
}

// Frames is the print drawn as it grows: Count pictures of Size × Size
// stacked top to bottom in one PNG, the i-th showing the print up to and
// including layer Layers[i], solid, and the rest faint. The last is the
// whole print. A printer at layer L shows the last frame whose layer is at
// most L.
type Frames struct {
	PNG         []byte
	Size        int
	Layers      []int
	TotalLayers int
}

// frameLayers is the layer each frame is cut after and the segment it is
// cut at: up to n layers spread evenly over the print, the last the whole
// print, snapped to the layers kept, without two frames alike.
func frameLayers(tp *Toolpath, n int) (layers, cuts []int) {
	total := tp.LayerCount
	if total < 2 || len(tp.LayerNos) == 0 {
		return nil, nil
	}
	n = min(n, total)
	last := -1
	for i := 1; i <= n; i++ {
		want := (i*total + n - 1) / n
		cut := tp.Len()
		for j, no := range tp.LayerNos {
			if no > want {
				cut = tp.Layers[j]
				break
			}
		}
		if i == n {
			want, cut = total, tp.Len()
		}
		if cut == last {
			layers[len(layers)-1] = want
			continue
		}
		layers, cuts, last = append(layers, want), append(cuts, cut), cut
	}
	return layers, cuts
}

// RenderFrames draws the print as it grows, in the dimetric view, with at
// most n frames, fewer (a fifth fewer at a time) when the strip would be
// over MaxFramesBytes. nil when
// there is too little to draw or the file has no layer marks.
func RenderFrames(tp *Toolpath, info Info, size, n int) *Frames {
	ranges := drawable(tp)
	if ranges == nil {
		return nil
	}
	l := newLayout(tp, ranges, size, "iso")
	colours := toolColours(info)
	c := newCanvas(size)
	for ; n >= 2; n = min(n-1, n*4/5) {
		layers, cuts := frameLayers(tp, n)
		if len(layers) < 2 {
			return nil
		}
		img := image.NewNRGBA(image.Rect(0, 0, size, size*len(layers)))
		frame := size * size * 4
		for i, cut := range cuts {
			c.reset()
			innerTo := cut
			if cut >= tp.Len() {
				innerTo = 0 // the whole print: its top hides the infill
			}
			c.draw(tp, ranges, l, cut, innerTo)
			zTop := float32(0)
			if cut > 0 {
				zTop = tp.Seg[5*(cut-1)+4]
			}
			c.shade(img.Pix[i*frame:(i+1)*frame], l, &colours, zTop)
		}
		data := encodePNG(img)
		if data == nil {
			return nil
		}
		if len(data) <= MaxFramesBytes {
			return &Frames{PNG: data, Size: size, Layers: layers, TotalLayers: tp.LayerCount}
		}
	}
	return nil
}

// FramesFromFile is RenderFrames of the G-code at path, or nil when nothing
// is drawn. It never fails: a failure is logged.
func FramesFromFile(path string, info Info) (f *Frames) {
	defer func() {
		if r := recover(); r != nil {
			logx.Errorf("drawing the print's growth frames failed; the print is recorded without them: %v", r)
			f = nil
		}
	}()
	tp, err := ReadToolpath(path)
	if err != nil {
		logx.Errorf("drawing the print's growth frames failed; the print is recorded without them: %v", err)
		return nil
	}
	return RenderFrames(tp, info, RenderSize, FrameCount)
}
