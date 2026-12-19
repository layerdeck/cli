package gcode

import (
	"bytes"
	"errors"
	"math"
	"os"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// What a feature is drawn as: not at all, as a wall, as a flat surface
// (top, bottom, bridge), or as infill, which is inside the walls and drawn
// only on the top layer of a print cut short (a growth frame).
const (
	classSkip  byte = 0
	classWall  byte = 1
	classFlat  byte = 2
	classInner byte = 3
)

var (
	// RenderMaxSegments: more than this are thinned, whole layers at a time.
	RenderMaxSegments = 300_000
	// BytesPerMove is G-code bytes per drawn segment, set low. It decides
	// how many layers a big file is thinned to while it is read.
	BytesPerMove = 48
)

const arcStepMM = 0.5 // an arc is drawn as chords about this long

// Python's bytes patterns: \s is [\t\n\v\f\r ], which RE2's \s is not (no \v).
var (
	featureRE   = regexp.MustCompile(`^;[\t\n\v\f\r ]*(?:FEATURE|TYPE):[\t\n\v\f\r ]*(.*?)[\t\n\v\f\r ]*$`)
	layerMarkRE = regexp.MustCompile(`^;[\t\n\v\f\r ]*(?:CHANGE_LAYER|LAYER_CHANGE|LAYER:)`)
	m620RE      = regexp.MustCompile(`^M620[\t\n\v\f\r ]+S(\d+)`)
	gMoves      = map[string]int{"G0": 0, "G00": 0, "G1": 1, "G01": 1, "G2": 2, "G02": 2, "G3": 3, "G03": 3}
	skipWords   = []string{"prime", "wipe", "skirt", "brim", "support", "custom", "purge", "flush", "ironing"}
	hiddenWords = []string{"internal", "sparse"} // Bambu and Orca infill inside the walls
	hiddenNames = map[string]bool{"fill": true, "infill": true, "solid infill": true}
	wallWords   = []string{"wall", "perimeter", "shell", "overhang"}
)

func asciiLower(b []byte) string {
	out := make([]byte, len(b))
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		out[i] = c
	}
	return string(out)
}

func containsAny(s string, words []string) bool {
	for _, w := range words {
		if bytes.Contains([]byte(s), []byte(w)) {
			return true
		}
	}
	return false
}

func featureClass(name []byte) byte {
	n := asciiLower(bytes.Trim(name, pyfmt.ASCIISpace))
	if containsAny(n, skipWords) {
		return classSkip
	}
	if containsAny(n, hiddenWords) || hiddenNames[n] {
		return classInner
	}
	if containsAny(n, wallWords) {
		return classWall
	}
	return classFlat
}

// Toolpath is the extrusion moves worth drawing: five float32 per segment
// (x0, y0, x1, y1, z) in Seg, the tool and feature class of each in Meta,
// and the segment index at each kept layer change in Layers, with that
// layer's number (1 for the first layer mark) at the same index of LayerNos.
// LayerCount is how many layer marks the file has, kept or not.
type Toolpath struct {
	Seg        []float32
	Meta       []byte
	Layers     []int
	LayerNos   []int
	LayerCount int
}

// Len is the number of segments.
func (t *Toolpath) Len() int { return len(t.Meta) / 2 }

func (t *Toolpath) add(x0, y0, x1, y1, z float64, tool int, cls byte) {
	t.Seg = append(t.Seg, float32(x0), float32(y0), float32(x1), float32(y1), float32(z))
	t.Meta = append(t.Meta, byte(tool), cls)
}

// arc adds an I/J arc as chords about arcStepMM long, 1 to 64 of them.
func (t *Toolpath) arc(tool int, cls byte, x, y, z, nx, ny, nz, i, j float64, clockwise bool) {
	cx, cy := x+i, y+j
	r := math.Hypot(i, j)
	a0 := math.Atan2(-j, -i)
	sweep := math.Atan2(ny-cy, nx-cx) - a0
	if clockwise {
		if sweep >= -1e-9 {
			sweep -= 2 * math.Pi
		}
	} else if sweep <= 1e-9 {
		sweep += 2 * math.Pi
	}
	steps := float64(math.Abs(sweep)*r/arcStepMM) + 1
	n := 64
	if steps < 64 { // also false for NaN and Inf: those draw the most chords, not a crash
		n = max(1, int(steps))
	}
	px, py := x, y
	for s := 1; s <= n; s++ {
		qx, qy, qz := nx, ny, nz
		if s != n {
			a := a0 + sweep*float64(s)/float64(n)
			qx, qy, qz = cx+float64(r*math.Cos(a)), cy+float64(r*math.Sin(a)), z+(nz-z)*float64(s)/float64(n)
		}
		t.add(px, py, qx, qy, qz, tool, cls)
		px, py = qx, qy
	}
}

// num is _num, float(word[1:]) on bytes: like pyfmt.ParseFloat, except that
// any byte outside ASCII refuses the number (Python reads Unicode digits
// only from a str).
func num(word []byte) (float64, bool) {
	for _, c := range word[1:] {
		if c >= utf8.RuneSelf {
			return 0, false
		}
	}
	v, err := pyfmt.ParseFloat(string(word[1:]))
	return v, err == nil
}

func isDigits(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

var errBareT = errors.New("a T command with no tool number")

// ReadToolpath streams the file once: every extruding G0 to G3 move (E
// increases) of a drawn feature, with the tool it was printed with.
// Positions follow G90/G91 and G92, the extruder M82/M83 and G92 E. The
// tool is the last T<n> or Bambu's M620 S<n>, n < 256. A layer is a
// `; CHANGE_LAYER`, `;LAYER_CHANGE` or `;LAYER:` comment. On a file big
// enough to be thinned anyway, only every k-th layer's walls are read
// (flat surfaces always are). A move that is not drawn is not parsed
// either, unless it changes Z.
func ReadToolpath(path string) (*Toolpath, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	tp := &Toolpath{}
	stride := max(1, int(math.Ceil(float64(st.Size())/float64(BytesPerMove)/float64(RenderMaxSegments))))
	var x, y, z, e float64
	absXYZ, relE := true, false
	tool, cls := 0, classWall
	layer, keep := 0, true
	draw := true   // whether the current feature and layer are drawn
	stale := false // x and y were not followed through moves that are not drawn
	var bad error
	err = eachLine(f, func(line []byte) bool {
		c := byte(0)
		if len(line) > 0 {
			c = line[0]
		}
		if c == ' ' || c == '\t' {
			line = bytes.TrimLeft(line, pyfmt.ASCIISpace)
			c = 0
			if len(line) > 0 {
				c = line[0]
			}
		}
		switch c {
		case 'G':
			if !draw && absXYZ && (len(line) < 2 || line[1] != '9') && !bytes.Contains(line, []byte("Z")) {
				stale = true
				return true
			}
			code := line
			if cut := bytes.IndexByte(line, ';'); cut >= 0 { //tui-text:allow G-code's comment mark
				code = line[:cut]
			}
			parts := bytes.FieldsFunc(code, pyfmt.IsASCIISpace)
			if len(parts) == 0 {
				return true
			}
			g, isMove := gMoves[string(parts[0])]
			if !isMove {
				switch string(parts[0]) {
				case "G90":
					absXYZ = true
				case "G91":
					absXYZ = false
				case "G92":
					for _, w := range parts[1:] {
						v, ok := num(w)
						if !ok {
							continue
						}
						switch w[0] {
						case 'E':
							e = v
						case 'X':
							x = v
						case 'Y':
							y = v
						case 'Z':
							z = v
						}
					}
				}
				return true
			}
			nx, ny, nz := x, y, z
			var de, i, j float64
			given := 0 // 1: X, 2: Y
			for _, w := range parts[1:] {
				if w[0] == 'F' {
					continue
				}
				v, ok := num(w)
				if !ok {
					continue
				}
				switch w[0] {
				case 'X':
					if absXYZ {
						nx = v
					} else {
						nx = x + v
					}
					given |= 1
				case 'Y':
					if absXYZ {
						ny = v
					} else {
						ny = y + v
					}
					given |= 2
				case 'E':
					if relE {
						de = v
					} else {
						de = v - e
						e = v
					}
				case 'Z':
					if absXYZ {
						nz = v
					} else {
						nz = z + v
					}
				case 'I':
					i = v
				case 'J':
					j = v
				}
			}
			if stale {
				stale = !(given == 3 && absXYZ && (relE || de != 0))
			} else if draw && de > 0 && (nx != x || ny != y) {
				if g >= 2 && (i != 0 || j != 0) {
					tp.arc(tool, cls, x, y, z, nx, ny, nz, i, j, g == 2)
				} else {
					tp.add(x, y, nx, ny, nz, tool, cls)
				}
			}
			x, y, z = nx, ny, nz
		case ';': //tui-text:allow G-code's comment mark
			if m := featureRE.FindSubmatch(line); m != nil {
				cls = featureClass(m[1])
			} else if layerMarkRE.Match(line) {
				layer++
				keep = layer%stride == 0
				if keep || layer == 1 { // everything before layer 1 is the start G-code
					tp.Layers = append(tp.Layers, tp.Len())
					tp.LayerNos = append(tp.LayerNos, layer)
				}
			} else {
				return true
			}
			draw = cls == classFlat || ((cls == classWall || cls == classInner) && keep)
		case 'T':
			var digits []byte
			if len(line) > 1 {
				fields := bytes.FieldsFunc(line[1:], pyfmt.IsASCIISpace)
				if len(fields) == 0 {
					bad = errBareT // Python raises IndexError here
					return false
				}
				digits = fields[0]
			}
			if isDigits(digits) {
				if n, err := strconv.Atoi(string(digits)); err == nil && n < 256 {
					tool = n
				}
			}
		case 'M':
			switch {
			case bytes.HasPrefix(line, []byte("M83")):
				relE = true
			case bytes.HasPrefix(line, []byte("M82")):
				relE = false
			default:
				if m := m620RE.FindSubmatch(line); m != nil {
					if n, err := strconv.Atoi(string(m[1])); err == nil && n < 256 {
						tool = n
					}
				}
			}
		}
		return true
	})
	if err != nil {
		return nil, err
	}
	if bad != nil {
		return nil, bad
	}
	tp.LayerCount = layer
	return tp, nil
}
