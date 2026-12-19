package bambu

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readGolden(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// TestPreviewCandidatesGolden compares previewCandidates with Python
// 1.6.13's preview_candidates (parity/preview.py writes the golden).
func TestPreviewCandidatesGolden(t *testing.T) {
	var cases []struct {
		GcodeFile   string   `json:"gcode_file"`
		SubtaskName string   `json:"subtask_name"`
		Candidates  []string `json:"candidates"`
	}
	readGolden(t, "../../../testdata/golden/preview/candidates.json", &cases)
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range cases {
		got := previewCandidates(c.GcodeFile, c.SubtaskName)
		if len(got) == 0 && len(c.Candidates) == 0 {
			continue
		}
		if !reflect.DeepEqual(got, c.Candidates) {
			t.Errorf("previewCandidates(%q, %q)\n got %q\nwant %q", c.GcodeFile, c.SubtaskName, got, c.Candidates)
		}
	}
}

// TestFindInListingGolden compares findInListing with Python's
// find_in_listing over the same folder listings.
func TestFindInListingGolden(t *testing.T) {
	var cases []struct {
		SubtaskName string              `json:"subtask_name"`
		Listing     map[string][]string `json:"listing"`
		Found       *string             `json:"found"`
	}
	readGolden(t, "../../../testdata/golden/preview/listing.json", &cases)
	if len(cases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range cases {
		got, _, err := findInListing(context.Background(), &fakeSource{listing: c.Listing}, c.SubtaskName)
		want := ""
		if c.Found != nil {
			want = *c.Found
		}
		if err != nil || got != want {
			t.Errorf("findInListing(%q) over %v = %q, %v; want %q", c.SubtaskName, c.Listing, got, err, want)
		}
	}
}

// TestPlateEvidenceGolden reads each testdata/preview 3MF as Python's
// plate_evidence does, for each gcode_file of the golden: the image, its
// member and the grams, or the same error.
func TestPlateEvidenceGolden(t *testing.T) {
	files, err := filepath.Glob("../../../testdata/preview/*.3mf")
	if err != nil || len(files) == 0 {
		t.Fatalf("no 3MF in testdata/preview (%v)", err)
	}
	for _, path := range files {
		name := strings.TrimSuffix(filepath.Base(path), ".3mf")
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var steps []struct {
				GcodeFile string    `json:"gcode_file"`
				Member    string    `json:"member"`
				PNGSHA256 string    `json:"png_sha256"`
				FilamentG []float64 `json:"filament_g"`
				Error     string    `json:"error"`
			}
			readGolden(t, filepath.Join("../../../testdata/golden/preview", name+".json"), &steps)
			for _, want := range steps {
				got, err := evidence(bytes.NewReader(data), int64(len(data)), want.GcodeFile)
				if want.Error != "" {
					if err == nil || err.Error() != want.Error {
						t.Errorf("%q: err = %v, want %q", want.GcodeFile, err, want.Error)
					}
					continue
				}
				if err != nil {
					t.Errorf("%q: %v", want.GcodeFile, err)
					continue
				}
				sum := ""
				if got.PNG != nil {
					s := sha256.Sum256(got.PNG)
					sum = hex.EncodeToString(s[:])
				}
				if got.Member != want.Member || sum != want.PNGSHA256 || !sameGrams(got.FilamentG, want.FilamentG) {
					t.Errorf("%q: member %q png %s grams %v; want %q %s %v",
						want.GcodeFile, got.Member, sum, got.FilamentG, want.Member, want.PNGSHA256, want.FilamentG)
				}
			}
		})
	}
}

// sameGrams treats nil and empty alike: Python's [] is Go's nil.
func sameGrams(a, b []float64) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}
