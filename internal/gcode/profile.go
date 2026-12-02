package gcode

import (
	"math"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// floats is _floats: every part of a per-filament list as a number, or
// nil when any part is not one.
func floats(value string) []float64 {
	parts := SplitList(value)
	out := make([]float64, 0, len(parts))
	for _, p := range parts {
		v, err := pyfmt.ParseFloat(p)
		if err != nil {
			return nil
		}
		out = append(out, v)
	}
	return out
}

// GramsPerMM is the grams in one millimetre of this slot's filament:
// cross-section times density. false when the file does not give both.
func GramsPerMM(info Info, slot int) (float64, bool) {
	diameter := floats(info.Flush["filament_diameter"])
	density := floats(info.Flush["filament_density"])
	if slot >= len(diameter) || slot >= len(density) || diameter[slot] <= 0 || density[slot] <= 0 {
		return 0, false
	}
	r := diameter[slot] / 2
	return math.Pi * (r * r) * density[slot] / 1000, true
}

// LayerProfile is the cumulative grams at the end of each layer, ending at
// the slicer's own total, so a failed print is charged in the slicer's
// units. nil when there is nothing extruded or more layers than the server
// accepts.
//
// On Bambu the firmware does the colour-change purge itself, so the purge
// is in the slicer's total but not in the toolpath. When the grams per mm
// are known (gramsPerMM > 0) and the tool was loaded, the toolpath is
// converted to grams and the missing part is split equally between the
// load layers. Otherwise, or when the toolpath already holds the whole
// total, the toolpath is scaled to the total.
func LayerProfile(raw []float64, totalG, gramsPerMM float64, loads []int) []float64 {
	if len(raw) > MaxProfileLayers+1 {
		return nil
	}
	clipped := make([]float64, len(raw))
	for i, x := range raw {
		if x > 0 { // max(0.0, x), which also turns NaN into 0 as Python does
			clipped[i] = x
		}
	}
	total := pyfmt.Sum(clipped)
	if total <= 0 {
		return nil
	}
	perLayer := make([]float64, len(clipped))
	scaled := func() {
		for i, x := range clipped {
			perLayer[i] = x / total * totalG
		}
	}
	if gramsPerMM > 0 && len(loads) > 0 {
		for i, x := range clipped {
			perLayer[i] = x * gramsPerMM
		}
		deficit := totalG - pyfmt.Sum(perLayer)
		if deficit > 0 {
			for _, layer := range loads {
				perLayer[min(layer, len(perLayer)-1)] += deficit / float64(len(loads))
			}
		} else {
			scaled()
		}
	} else {
		scaled()
	}
	out := make([]float64, len(perLayer))
	run := 0.0
	for i, x := range perLayer {
		run += x
		out[i] = pyfmt.Round(run, 2)
	}
	// The rounding remainder goes on the last layer, never below the one
	// before it: the server rejects a profile that decreases.
	prev := 0.0
	if len(out) > 1 {
		prev = out[len(out)-2]
	}
	out[len(out)-1] = math.Max(prev, pyfmt.Round(totalG, 2))
	return out
}
