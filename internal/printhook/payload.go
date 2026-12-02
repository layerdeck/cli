package printhook

import (
	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

// MaxBodyBytes: POST /v1/prints refuses a body over 1 MiB. A larger body is
// sent without its preview, then without its layer profiles.
const MaxBodyBytes = 900_000

// Filament is a consumption's filament as the slicer named it.
type Filament struct {
	Vendor    string `json:"vendor"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	ColourHex string `json:"colour_hex"`
}

// Consumption is one filament with non-zero usage. Slot is the slicer's
// filament index, which is the flat AMS slot the mapping was made against.
type Consumption struct {
	Slot       int       `json:"slot"`
	EstimatedG float64   `json:"estimated_g"`
	Filament   Filament  `json:"filament"`
	LayerG     []float64 `json:"layer_g,omitempty"`
}

// Body is POST /v1/prints, field for field as layerdeck_print.py sends it.
type Body struct {
	Source           string         `json:"source"`
	GCodeHash        string         `json:"gcode_hash"`
	ProjectName      string         `json:"project_name"`
	PlateName        string         `json:"plate_name"`
	Engine           string         `json:"engine"`
	SlicerVersion    string         `json:"slicer_version"`
	PrinterModel     string         `json:"printer_model"`
	Consumptions     []Consumption  `json:"consumptions"`
	NozzleDiameterMM float64        `json:"nozzle_diameter_mm,omitempty"`
	FlushG           *float64       `json:"flush_g,omitempty"`
	FlushChanges     *int           `json:"flush_changes,omitempty"`
	Preview          *gcode.Preview `json:"preview,omitempty"`
	// SlicedAt is when it was sliced, UTC, "2006-01-02T15:04:05Z". The hook
	// sets it after FitBody, so a print sent late from the outbox is dated
	// to its slice. --dry-run prints the body without it, as Python does.
	SlicedAt string `json:"sliced_at,omitempty"`
}

func at(values []string, i int) string {
	if i < len(values) {
		return values[i]
	}
	return ""
}

// Consumptions is one entry per filament with non-zero usage. With raw and
// loads from the scan, each also carries layer_g; every profile has the
// same length, so layers line up across slots.
func Consumptions(info gcode.Info, raw map[int][]float64, loads map[int][]int) []Consumption {
	layers := 0
	for _, per := range raw {
		layers = max(layers, len(per))
	}
	out := []Consumption{}
	for i, grams := range info.FilamentUsedG {
		if !(grams > 0) {
			continue
		}
		c := Consumption{
			Slot:       i,
			EstimatedG: grams,
			Filament: Filament{
				Vendor:    at(info.FilamentVendor, i),
				Name:      at(info.FilamentName, i),
				Type:      at(info.FilamentType, i),
				ColourHex: gcode.NormaliseColour(at(info.FilamentColour, i)),
			},
		}
		padded := make([]float64, layers)
		copy(padded, raw[i])
		gpm, _ := gcode.GramsPerMM(info, i)
		if profile := gcode.LayerProfile(padded, grams, gpm, loads[i]); len(profile) > 0 {
			c.LayerG = profile
		}
		out = append(out, c)
	}
	return out
}

func estimateSafely(info gcode.Info, changes map[gcode.Change]int) (est *gcode.FlushEstimate) {
	defer func() {
		if r := recover(); r != nil {
			logx.Errorf("flush estimate failed; the print is recorded without it: %v", r)
			est = nil
		}
	}()
	return gcode.EstimateFlush(info, changes)
}

// Build is the print as POST /v1/prints carries it, and the purge
// estimate. It reads the file and never writes to it.
func Build(path string) (Body, *gcode.FlushEstimate, error) {
	info, err := gcode.Parse(path)
	if err != nil {
		return Body{}, nil, err
	}
	scan, err := gcode.ScanToolpath(path)
	if err != nil {
		return Body{}, nil, err
	}
	project, plate := SliceNames(path) // read first: the slicer deletes its temp folder after the hook
	body := Body{
		Source:           "script",
		GCodeHash:        scan.Hash,
		ProjectName:      project,
		PlateName:        plate,
		Engine:           info.Engine,
		SlicerVersion:    info.SlicerVersion,
		PrinterModel:     info.PrinterModel,
		Consumptions:     Consumptions(info, scan.Raw, scan.Loads),
		NozzleDiameterMM: info.NozzleDiameterMM,
	}
	est := estimateSafely(info, scan.Changes)
	// The server shows the purge on the print and never debits it: the
	// slicers already count it in each filament's grams.
	if est != nil && len(est.Pairs) > 0 {
		grams := pyfmt.Round(est.FlushG, 2)
		changes := 0
		for _, p := range est.Pairs {
			changes += p.Changes
		}
		body.FlushG, body.FlushChanges = &grams, &changes
	}
	if p := gcode.ThumbnailPreview(path); p != nil {
		body.Preview = p
	} else if p := gcode.RenderedPreview(path, info, "iso"); p != nil {
		body.Preview = p
	}
	return body, est, nil
}

// FitBody is the body as sent. Over MaxBodyBytes the preview goes first
// (logged); when it is still over, every layer_g goes too (logged). A failed
// print is then charged by the printer's progress instead. The caller's
// body is not changed.
func FitBody(body Body) Body {
	size := len(Encode(body))
	if size <= MaxBodyBytes {
		return body
	}
	slim := body
	if slim.Preview != nil {
		slim.Preview = nil
		logx.Warnf("the print is %d bytes with its preview, over %d: sending it without", size, MaxBodyBytes)
		size = len(Encode(slim))
		if size <= MaxBodyBytes {
			return slim
		}
	}
	cons := make([]Consumption, len(body.Consumptions))
	for i, c := range body.Consumptions {
		c.LayerG = nil
		cons[i] = c
	}
	slim.Consumptions = cons
	logx.Warnf("the print is %d bytes with its layer profiles, over %d: sending it without layer_g", size, MaxBodyBytes)
	return slim
}
