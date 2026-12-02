package printhook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type nameCase struct {
	Case       string `json:"case"`
	GCode      string `json:"gcode"`
	OutputName string `json:"output_name"`
	Project    string `json:"project"`
	Plate      string `json:"plate"`
}

func TestGoldenNamesMatchThePythonReference(t *testing.T) {
	raw, err := os.ReadFile(fixturePath(filepath.Join("golden", "names.json")))
	if err != nil {
		t.Fatal("no names golden: run devbox run -- task parity:golden")
	}
	var cases []nameCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		gcode := fixturePath(filepath.Join("names", filepath.FromSlash(c.GCode)))
		switch c.OutputName {
		case "":
			t.Setenv("SLIC3R_PP_OUTPUT_NAME", "")
		case "$GCODE":
			t.Setenv("SLIC3R_PP_OUTPUT_NAME", gcode)
		default:
			t.Setenv("SLIC3R_PP_OUTPUT_NAME", c.OutputName)
		}
		if project, plate := SliceNames(gcode); project != c.Project || plate != c.Plate {
			t.Errorf("%s (%s, output name %q): got %q, %q; Python %q, %q", c.Case, c.GCode, c.OutputName, project, plate, c.Project, c.Plate)
		}
	}
}
