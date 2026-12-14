package gcode

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/layerdeck/cli/internal/pyfmt"
)

// FlushPair is the purge of every change from Source to Target.
type FlushPair struct {
	Source, Target, Changes int
	VolumeMM3               float64 // per change, after the multiplier
	Grams                   float64
}

// FlushEstimate is the grams purged on filament changes, from the
// slicer's own flush volumes.
type FlushEstimate struct {
	Pairs      []FlushPair // costliest first
	FlushG     float64
	TotalG     float64
	Multiplier float64
	Into       map[string]bool // infill, objects, support
	Advice     []string
}

// Share is the purge as a part of the slice's total.
func (e *FlushEstimate) Share() float64 {
	if e.TotalG == 0 {
		return 0
	}
	return e.FlushG / e.TotalG
}

func flushValue(info Info, key, fallback string) string {
	if v, ok := info.Flush[key]; ok {
		return v
	}
	return fallback
}

// EstimateFlush is changes × matrix volume × multiplier × the density of
// the filament flushed in, per ordered pair. nil when the file does not
// say enough. With flushing into infill, objects or support, some of it
// ends up in the print instead of the chute.
func EstimateFlush(info Info, changes map[Change]int) *FlushEstimate {
	n := len(info.FilamentType)
	matrix := floats(info.Flush["flush_volumes_matrix"])
	if n < 2 || len(matrix) < n*n {
		return nil
	}
	// A multi-nozzle printer writes one n×n block per nozzle; the first is
	// the main nozzle's.
	matrix = matrix[:n*n]
	multiplier := 1.0
	if m := floats(flushValue(info, "flush_multiplier", "1")); len(m) > 0 {
		multiplier = m[0]
	}
	density := floats(info.Flush["filament_density"])

	keys := make([]Change, 0, len(changes))
	for k := range changes {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(a, b int) bool {
		if keys[a].From != keys[b].From {
			return keys[a].From < keys[b].From
		}
		return keys[a].To < keys[b].To
	})
	var pairs []FlushPair
	for _, k := range keys {
		i, j, count := k.From, k.To, changes[k]
		if i < 0 || i >= n || j < 0 || j >= n || i == j {
			continue
		}
		volume := matrix[i*n+j] * multiplier
		rho := 1.24
		if j < len(density) && density[j] > 0 {
			rho = density[j]
		}
		pairs = append(pairs, FlushPair{i, j, count, volume, float64(count) * volume * rho / 1000})
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].Grams > pairs[b].Grams })

	into := map[string]bool{}
	for _, k := range []string{"infill", "objects", "support"} {
		into[k] = pyfmt.Strip(flushValue(info, "flush_into_"+k, "0")) == "1"
	}
	grams := make([]float64, len(pairs))
	for i, p := range pairs {
		grams[i] = p.Grams
	}
	est := &FlushEstimate{
		Pairs:      pairs,
		FlushG:     pyfmt.Sum(grams),
		TotalG:     pyfmt.Sum(info.FilamentUsedG),
		Multiplier: multiplier,
		Into:       into,
	}
	est.Advice = flushAdvice(est, info)
	return est
}

func at(values []string, i int) string {
	if i >= 0 && i < len(values) {
		return values[i]
	}
	return ""
}

func filamentName(info Info, i int) string {
	var parts []string
	for _, x := range []string{at(info.FilamentType, i), at(info.FilamentColour, i)} {
		if x != "" {
			parts = append(parts, x)
		}
	}
	return fmt.Sprintf("%d (%s)", i+1, strings.Join(parts, " "))
}

// luminance is the relative luminance of #RRGGBB, for telling light from
// dark only.
func luminance(hexColour string) (float64, bool) {
	c := strings.TrimLeft(pyfmt.Strip(hexColour), "#")
	if len(c) < 6 {
		return 0, false
	}
	var lin [3]float64
	for k, i := range []int{0, 2, 4} {
		v, err := strconv.ParseUint(c[i:i+2], 16, 8)
		if err != nil {
			return 0, false
		}
		x := float64(v) / 255
		if x <= 0.04045 {
			lin[k] = x / 12.92
		} else {
			lin[k] = math.Pow((x+0.055)/1.055, 2.4)
		}
	}
	return float64(0.2126*lin[0]) + float64(0.7152*lin[1]) + float64(0.0722*lin[2]), true
}

func darker(info Info, source, target int) bool {
	if max(source, target) >= len(info.FilamentColour) {
		return false
	}
	a, okA := luminance(info.FilamentColour[source])
	b, okB := luminance(info.FilamentColour[target])
	return okA && okB && b < a*0.5
}

// pyNonFinite is how Python spells an infinity or NaN; Go writes +Inf.
func pyNonFinite(x float64) (string, bool) {
	switch {
	case math.IsNaN(x):
		return "nan", true
	case math.IsInf(x, 1):
		return "inf", true
	case math.IsInf(x, -1):
		return "-inf", true
	}
	return "", false
}

// pyF formats like Python's "{:.<prec>f}".
func pyF(x float64, prec int) string {
	if s, ok := pyNonFinite(x); ok {
		return s
	}
	return strconv.FormatFloat(x, 'f', prec, 64)
}

// pyG formats like Python's "{:g}": six significant digits, no trailing
// zeros.
func pyG(x float64) string {
	if s, ok := pyNonFinite(x); ok {
		return s
	}
	return strconv.FormatFloat(x, 'g', 6, 64)
}

// flushAdvice is the advice for the next slice, most saving first. Nothing
// here changes the G-code: a smaller purge has to come from the slicer.
func flushAdvice(est *FlushEstimate, info Info) []string {
	if est.FlushG < 0.5 {
		return nil
	}
	changes := 0
	for _, p := range est.Pairs {
		changes += p.Changes
	}
	worst := est.Pairs[0]
	out := []string{fmt.Sprintf(
		"%d filament changes purge about %s g. The costliest is %s → %s: %d × %s mm³ = %s g. "+
			"Fewer changes save the most: group a colour's parts on one plate or print by object, "+
			"so a colour is loaded once rather than once per layer.",
		changes, pyF(est.FlushG, 1), filamentName(info, worst.Source), filamentName(info, worst.Target),
		worst.Changes, pyF(worst.VolumeMM3, 0), pyF(worst.Grams, 1))}
	if !est.Into["infill"] {
		out = append(out, "Flush into infill is off. Turning it on prints part of each purge as infill that is hidden "+
			"anyway; it needs enough sparse infill on the changing layers, and a dark colour can show "+ //tui-text:allow layerdeck_print.py's words, compared byte for byte by the parity goldens
			"through thin light walls.")
	}
	if !est.Into["objects"] {
		out = append(out, "If a part on the plate can take any colour inside (a jig, a test piece), Flush into objects "+
			"sends purge into it instead of the chute.")
	}
	if est.Multiplier > 1 {
		out = append(out, fmt.Sprintf("The flush multiplier is %s. At 1 the slicer's own volumes apply; "+ //tui-text:allow layerdeck_print.py's words, compared byte for byte by the parity goldens
			"that alone would save about %s g here.", pyG(est.Multiplier), pyF(est.FlushG*(1-1/est.Multiplier), 1)))
	}
	var dark []FlushPair
	for _, p := range est.Pairs {
		if darker(info, p.Source, p.Target) {
			dark = append(dark, p)
		}
	}
	if len(dark) > 0 {
		grams := make([]float64, len(dark))
		for i, p := range dark {
			grams[i] = p.Grams
		}
		trim := pyfmt.Sum(grams) * 0.3
		if trim >= 0.5 {
			var names []string
			for _, p := range dark[:min(3, len(dark))] {
				names = append(names, filamentName(info, p.Source)+" → "+filamentName(info, p.Target))
			}
			out = append(out, fmt.Sprintf("Changes to a darker colour (%s) hide the old colour easily. Lowering those matrix "+
				"entries by about 30%% would save roughly %s g; keep changes to a lighter colour "+ //tui-text:allow layerdeck_print.py's words, compared byte for byte by the parity goldens
				"as they are, and check the first print for streaks.", strings.Join(names, ", "), pyF(trim, 1)))
		}
	}
	return out
}

// FormatFlush is the estimate as --flush prints it and the log records it.
func FormatFlush(est *FlushEstimate) string {
	if est == nil {
		return "flush estimate: not enough in the file (one filament, or no flush volume matrix)"
	}
	if len(est.Pairs) == 0 {
		return "flush estimate: no filament changes in this print"
	}
	head := fmt.Sprintf("flush estimate: about %s g goes to purging", pyF(est.FlushG, 1))
	if 0 < est.FlushG && est.FlushG <= est.TotalG {
		head += fmt.Sprintf(", %s%% of the slice's %s g", pyF(est.Share()*100, 0), pyF(est.TotalG, 1))
	} else if est.TotalG != 0 {
		head += fmt.Sprintf("; the slice reports %s g in all", pyF(est.TotalG, 1)) //tui-text:allow layerdeck_print.py's words, compared byte for byte by the parity goldens
	}
	if est.Into["infill"] || est.Into["objects"] || est.Into["support"] {
		head += " (an upper bound: some is flushed into the print)"
	}
	lines := []string{head}
	for _, a := range est.Advice {
		lines = append(lines, "  - "+a)
	}
	return strings.Join(lines, "\n")
}
