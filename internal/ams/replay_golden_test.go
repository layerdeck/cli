package ams

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// TestReplayGolden compares the loads replayed from each capture of
// testdata/ams with what Python 1.6.13's replay_loads finds in it
// (parity/ams.py writes both).
func TestReplayGolden(t *testing.T) {
	cases, err := filepath.Glob("../../testdata/ams/replay_*.json")
	if err != nil || len(cases) == 0 {
		t.Fatalf("no replay cases (%v)", err)
	}
	for _, path := range cases {
		t.Run(strings.TrimSuffix(filepath.Base(path), ".json"), func(t *testing.T) {
			var doc map[string]any
			readJSON(t, path, &doc)
			var want any
			readJSON(t, filepath.Join("../../testdata/golden/ams", filepath.Base(path)), &want)
			raw, err := json.Marshal(replay(doc))
			if err != nil {
				t.Fatal(err)
			}
			var got any
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got == nil {
				got = []any{}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("loads differ from Python's\n got: %s\nwant: %v", raw, want)
			}
		})
	}
}
