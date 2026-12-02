package gcode

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// expected is the hand-written sidecar schema of testdata/README.md.
type expected struct {
	Engine           string         `json:"engine"`
	SlicerVersion    string         `json:"slicer_version"`
	PrinterModel     string         `json:"printer_model"`
	NozzleDiameterMM float64        `json:"nozzle_diameter_mm"`
	FilamentUsedG    []float64      `json:"filament_used_g"`
	FilamentType     []string       `json:"filament_type"`
	FilamentVendor   []string       `json:"filament_vendor"`
	FilamentColour   []string       `json:"filament_colour"`
	FilamentName     []string       `json:"filament_name"`
	TotalLayers      int            `json:"total_layers"`
	FirstLayer       map[string]int `json:"first_layer"`
}

func fixturePath(name string) string {
	return filepath.Join("..", "..", "testdata", name)
}

func loadExpected(t *testing.T, name string) expected {
	t.Helper()
	raw, err := os.ReadFile(fixturePath(name + ".expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var e expected
	if err := json.Unmarshal(raw, &e); err != nil {
		t.Fatal(err)
	}
	return e
}

// writeGCode writes text to a fresh plate_1.gcode and returns its path.
func writeGCode(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plate_1.gcode")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
