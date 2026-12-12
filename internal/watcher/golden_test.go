package watcher

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// goldenBase is parity/bridge.py's BASE: report n is seen 30 s after n-1.
const goldenBase = 1764500000

type goldenStep struct {
	Events   []JobEvent    `json:"events"`
	Progress *Progress     `json:"progress"`
	Complete bool          `json:"complete"`
	Trays    []driver.Tray `json:"trays"`
}

// TestBridgeGolden replays every case of testdata/bridge through the Bambu
// State, the Tracker and the progress body, and compares what the watcher
// would send with what Python 1.6.13 (material 94ad47cc) sends, step by
// step (parity/bridge.py writes testdata/golden/bridge).
func TestBridgeGolden(t *testing.T) {
	cases, err := filepath.Glob("../../testdata/bridge/*.json")
	if err != nil || len(cases) == 0 {
		t.Fatalf("no cases in testdata/bridge (%v)", err)
	}
	for _, path := range cases {
		t.Run(filepath.Base(path), func(t *testing.T) {
			reports := readReports(t, path)
			var golden struct {
				Steps []json.RawMessage `json:"steps"`
			}
			readJSON(t, filepath.Join("../../testdata/golden/bridge", filepath.Base(path)), &golden)
			if len(golden.Steps) != len(reports) {
				t.Fatalf("%d steps in the golden, %d reports", len(golden.Steps), len(reports))
			}
			state := bambu.NewState()
			var tracker Tracker
			emptied := map[int]bool{}
			for n, msg := range reports {
				now := time.Unix(goldenBase+30*int64(n), 0).UTC()
				changed := state.Apply(msg)
				job := state.Job(now)
				report := state.Report(bambu.DefaultAMSModel)
				if changed {
					for _, tr := range report.Trays {
						if tr.State == driver.TrayEmpty {
							emptied[tr.Slot] = true
						}
					}
				}
				step := goldenStep{
					Events: append([]JobEvent{}, tracker.Observe(job, now)...), Progress: progressBody(job),
					Complete: report.Complete, Trays: []driver.Tray{},
				}
				for _, tr := range report.Trays {
					tr.Reloaded = emptied[tr.Slot] && tr.State != driver.TrayEmpty
					step.Trays = append(step.Trays, tr)
				}
				got, err := json.Marshal(step)
				if err != nil {
					t.Fatal(err)
				}
				if !sameJSON(t, got, golden.Steps[n]) {
					t.Errorf("report %d:\n go:     %s\n python: %s", n, got, compact(t, golden.Steps[n]))
				}
			}
		})
	}
}

func readReports(t *testing.T, path string) []map[string]any {
	t.Helper()
	var raw json.RawMessage
	readJSON(t, path, &raw)
	var list []map[string]any
	if json.Unmarshal(raw, &list) == nil {
		return list
	}
	var one map[string]any
	if err := json.Unmarshal(raw, &one); err != nil {
		t.Fatal(err)
	}
	return []map[string]any{one}
}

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

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	return reflect.DeepEqual(x, y)
}

func compact(t *testing.T, raw []byte) string {
	t.Helper()
	var v any
	_ = json.Unmarshal(raw, &v)
	out, _ := json.Marshal(v)
	return string(out)
}
