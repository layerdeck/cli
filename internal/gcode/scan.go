package gcode

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"regexp"
	"strconv"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// MaxProfileLayers is the most layers a layer_g may cover; the server
// refuses more.
const MaxProfileLayers = 20000

// Change is a filament change from one tool to another.
type Change struct{ From, To int }

// Scan is what one pass over the toolpath gives (scan_toolpath).
type Scan struct {
	// Hash is the SHA-256 of every line that is not a comment, the
	// server's idempotency key: a re-slice with a new timestamp in the
	// header is the same print.
	Hash string
	// Changes counts T<n> changes per ordered pair. The first T loads the
	// starting filament and is not a change. Unloads (T255, T1000) are
	// kept; the estimate drops them.
	Changes map[Change]int
	// Raw is the millimetres of filament each tool (n < 256) extruded on
	// each layer. Index 0 is everything before layer 1. Every list has the
	// same length, the highest layer + 1.
	Raw map[int][]float64
	// Loads is the layer of each load of each tool: a T<n>, n < 256, that
	// is not already the loaded tool.
	Loads map[int][]int
}

// The patterns are layerdeck_print.py's bytes patterns. Python's bytes \s
// is [ \t\n\r\f\v]; RE2's \s has no \v, so each \s is spelled out as
// [\t\n\v\f\r ]. \d and \b are ASCII in both.
var (
	m73LayerRE      = regexp.MustCompile(`^[\t\n\v\f\r ]*M73[\t\n\v\f\r ]+.*\bL(\d+)`)
	layerCommentRE  = regexp.MustCompile(`^[\t\n\v\f\r ]*;[\t\n\v\f\r ]*(CHANGE_LAYER|LAYER_CHANGE)[\t\n\v\f\r ]*$`)
	moveRE          = regexp.MustCompile(`^[\t\n\v\f\r ]*G[0-3]\b`)
	eRE             = regexp.MustCompile(`\bE(-?\d*\.?\d+)`)
	g92eRE          = regexp.MustCompile(`^[\t\n\v\f\r ]*G92\b.*\bE(-?\d*\.?\d+)`)
	extrusionModeRE = regexp.MustCompile(`^[\t\n\v\f\r ]*M8([23])\b`)
	toolRE          = regexp.MustCompile(`^[\t\n\v\f\r ]*T(\d+)\b`)
)

// bigAtoi reads digits; a number too large for an int is math.MaxInt,
// which every caller treats as "far too high" as Python's big int would be.
func bigAtoi(digits []byte) int {
	n, err := strconv.Atoi(string(digits))
	if err != nil {
		return math.MaxInt
	}
	return n
}

func isComment(line []byte) bool {
	return bytes.HasPrefix(bytes.TrimLeft(line, pyfmt.ASCIISpace), []byte(";")) //tui-text:allow G-code's comment mark
}

// HashFile is the Hash ScanToolpath gives the G-code at path, the SHA-256
// of every line that is not a comment, read in one pass that keeps nothing
// else: the bridge sends it with a preview to name the G-code drawn.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	err = eachLine(f, func(line []byte) bool {
		if !isComment(line) {
			h.Write(line)
		}
		return true
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hasM73Layers(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	found := false
	err = eachLine(f, func(line []byte) bool {
		found = m73LayerRE.Match(line)
		return !found
	})
	return found, err
}

// ScanToolpath reads the file once (after a quick pass that decides how
// layers are counted). A layer is `M73 L<n>` when the file has any (what a
// Bambu printer reports as layer_num), otherwise each `; CHANGE_LAYER` or
// `;LAYER_CHANGE` comment. A file with a layer above MaxProfileLayers has
// empty Raw and Loads, never truncated ones.
func ScanToolpath(path string) (Scan, error) {
	s := Scan{Changes: map[Change]int{}, Raw: map[int][]float64{}, Loads: map[int][]int{}}
	byM73, err := hasM73Layers(path)
	if err != nil {
		return s, err
	}
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	current, loaded := -1, -1 // -1: no tool yet
	layer, lastLayer := 0, 0
	tooLong := false
	relative := true
	lastE := 0.0
	setLayer := func(n int) {
		layer = n
		lastLayer = max(lastLayer, layer)
		tooLong = tooLong || layer > MaxProfileLayers
	}
	err = eachLine(f, func(line []byte) bool {
		if isComment(line) {
			if !byM73 && layerCommentRE.Match(line) {
				setLayer(layer + 1)
			}
			return true
		}
		h.Write(line)
		if byM73 {
			if m := m73LayerRE.FindSubmatch(line); m != nil {
				setLayer(bigAtoi(m[1]))
				return true
			}
		}
		if m := extrusionModeRE.FindSubmatch(line); m != nil {
			relative = m[1][0] == '3'
			return true
		}
		if m := g92eRE.FindSubmatch(line); m != nil {
			lastE, _ = strconv.ParseFloat(string(m[1]), 64)
			return true
		}
		if moveRE.Match(line) {
			code := line
			if cut := bytes.IndexByte(line, ';'); cut >= 0 { //tui-text:allow G-code's comment mark
				code = line[:cut]
			}
			if m := eRE.FindSubmatch(code); m != nil {
				e, _ := strconv.ParseFloat(string(m[1]), 64)
				delta := e
				if !relative {
					delta = e - lastE
					lastE = e
				}
				if loaded >= 0 && !tooLong {
					per := s.Raw[loaded]
					for len(per) < layer+1 {
						per = append(per, 0)
					}
					per[layer] += delta
					s.Raw[loaded] = per
				}
				return true
			}
		}
		m := toolRE.FindSubmatch(line)
		if m == nil {
			return true
		}
		tool := bigAtoi(m[1])
		if current >= 0 && tool != current {
			s.Changes[Change{current, tool}]++
		}
		current = tool
		if tool < 256 && tool != loaded { // T1000, T65535 and the like are unloads
			loaded = tool
			if !tooLong {
				s.Loads[tool] = append(s.Loads[tool], layer)
			}
		}
		return true
	})
	if err != nil {
		return s, err
	}
	s.Hash = hex.EncodeToString(h.Sum(nil))
	if tooLong {
		s.Raw, s.Loads = map[int][]float64{}, map[int][]int{}
	}
	for tool, per := range s.Raw {
		for len(per) < lastLayer+1 {
			per = append(per, 0)
		}
		s.Raw[tool] = per
	}
	return s, nil
}
