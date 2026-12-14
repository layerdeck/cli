// Package gcode reads what layerdeck_print.py reads from a slice: the
// slicer's comment metadata, the toolpath (hash, tool changes, extrusion per
// layer), the purge estimate, and the plate preview. It never writes to the
// file.
package gcode

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/layerdeck/cli/internal/pyfmt"
)

const (
	// TailBytes: the usage and config block sits at the end, and a
	// multi-filament config block is large.
	TailBytes = 256 * 1024
	// HeadScanBytes: Bambu Studio writes base64 thumbnails before the
	// generator line.
	HeadScanBytes = 512 * 1024
)

// Info is what the slicer wrote about the slice in comments.
type Info struct {
	Engine           string
	SlicerVersion    string
	PrinterModel     string
	NozzleDiameterMM float64 // 0 when the file gives none
	FilamentUsedG    []float64
	FilamentType     []string
	FilamentVendor   []string
	FilamentColour   []string
	FilamentName     []string
	ExtruderColour   []string
	Flush            map[string]string // the keys in flushKeys, raw
}

// Comment keys, as Bambu Studio 2.x and OrcaSlicer 2.x write them (KEYS in
// layerdeck_print.py). Bambu Studio 2.8 moved the per-filament weight into
// the header and renamed it.
var usedGramsKeys = map[string]bool{"filament used [g]": true, "total filament weight [g]": true}

var flushKeys = map[string]bool{
	"flush_volumes_matrix": true,
	"flush_multiplier":     true,
	"flush_into_infill":    true,
	"flush_into_objects":   true,
	"flush_into_support":   true,
	"filament_density":     true,
	"filament_diameter":    true,
}

// engineRE is _ENGINE_RE, a Python str pattern with IGNORECASE, so its
// \s, \d and case folding are Unicode. RE2's are not, so they are spelled
// out: \s is what str.isspace() accepts (\x1c-\x1f included), \d is
// \p{Nd}, and Python's "i" also matches U+0131 and U+0130 (RE2's (?i)
// already matches U+017F for "s").
var engineRE = regexp.MustCompile(`(?i)(BambuStud[i\x{131}\x{130}]o|OrcaSl[i\x{131}\x{130}]cer|PrusaSl[i\x{131}\x{130}]cer)` +
	`[\t\n\v\f\r \x{1c}-\x{1f}\x{85}\x{a0}\x{1680}\x{2000}-\x{200a}\x{2028}\x{2029}\x{202f}\x{205f}\x{3000}]+` +
	`v?([\p{Nd}.]+)`)

// pyLower is str.lower() on an engine name. Go's ToLower maps U+0130 to
// "i"; Python's full case mapping gives "i\u0307".
func pyLower(s string) string {
	return strings.ToLower(strings.ReplaceAll(s, "\u0130", "i\u0307"))
}

// EngineNames maps the generator name, lower-cased, to the API's engine
// value.
var EngineNames = map[string]string{
	"bambustudio": "bambu_studio",
	"orcaslicer":  "orca_slicer",
	"prusaslicer": "prusa_slicer",
}

// SplitList splits a per-filament value: ';' inside the config block, ','
// on the usage lines, values possibly quoted.
func SplitList(value string) []string {
	value = pyfmt.Strip(value)
	if value == "" {
		return []string{}
	}
	sep := ","
	if strings.Contains(value, ";") { //tui-text:allow the slicer config's list separator
		sep = ";" //tui-text:allow the slicer config's list separator
	}
	parts := strings.Split(value, sep)
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.Trim(pyfmt.Strip(p), `"`)
	}
	return out
}

var colourRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}(?:[0-9a-fA-F]{2})?$`)

// NormaliseColour upper-cases a hex colour and drops the alpha byte the
// slicers append (#RRGGBBAA -> #RRGGBB). Anything else is left exactly as
// the slicer wrote it; the server validates it.
func NormaliseColour(value string) string {
	v := pyfmt.Strip(value)
	if colourRE.MatchString(v) {
		return strings.ToUpper(v[:7])
	}
	return v
}

type pair struct{ key, value string }

func commentPairs(chunk []byte) []pair {
	var out []pair
	for _, raw := range pyfmt.SplitLines(pyfmt.Decode(chunk)) {
		line := pyfmt.Strip(raw)
		if !strings.HasPrefix(line, ";") { //tui-text:allow G-code's comment mark
			continue
		}
		body := line[1:]
		var key, value string
		if k, v, ok := strings.Cut(body, "="); ok {
			key, value = k, v
		} else if k, v, ok := strings.Cut(body, ":"); ok {
			key, value = k, v
		} else {
			continue
		}
		out = append(out, pair{pyfmt.Strip(key), pyfmt.Strip(value)})
	}
	return out
}

// Parse reads the slicer's metadata from the head and the tail of the file.
// Both regions are scanned, head first, so a later value wins: a recorded
// format change cannot silently erase metadata.
func Parse(path string) (Info, error) {
	info := Info{Flush: map[string]string{}}
	f, err := os.Open(path)
	if err != nil {
		return info, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return info, err
	}
	head := make([]byte, HeadScanBytes)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return info, err
	}
	head = head[:n]
	if m := engineRE.FindStringSubmatch(pyfmt.Decode(head)); m != nil {
		name := pyLower(m[1])
		info.Engine = name
		if wire, ok := EngineNames[name]; ok {
			info.Engine = wire
		}
		info.SlicerVersion = m[2]
	}
	if _, err := f.Seek(max(0, st.Size()-TailBytes), io.SeekStart); err != nil {
		return info, err
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return info, err
	}
	for _, kv := range append(commentPairs(head), commentPairs(tail)...) {
		switch {
		case usedGramsKeys[kv.key]:
			grams := []float64{}
			for _, x := range SplitList(kv.value) {
				if x == "" {
					continue
				}
				g, err := pyfmt.ParseFloat(x)
				if err != nil {
					return info, fmt.Errorf("%s: %q is not a number of grams", kv.key, x)
				}
				grams = append(grams, g)
			}
			info.FilamentUsedG = grams
		case kv.key == "filament_type":
			info.FilamentType = SplitList(kv.value)
		case kv.key == "filament_vendor":
			info.FilamentVendor = SplitList(kv.value)
		case kv.key == "filament_colour":
			info.FilamentColour = SplitList(kv.value)
		case kv.key == "filament_settings_id":
			info.FilamentName = SplitList(kv.value)
		case kv.key == "extruder_colour":
			info.ExtruderColour = SplitList(kv.value)
		case flushKeys[kv.key]:
			info.Flush[kv.key] = kv.value
		case kv.key == "printer_model":
			info.PrinterModel = kv.value
		case kv.key == "nozzle_diameter":
			if parts := SplitList(kv.value); len(parts) > 0 {
				if d, err := pyfmt.ParseFloat(parts[0]); err == nil {
					info.NozzleDiameterMM = d
				}
			}
		}
	}
	return info, nil
}
