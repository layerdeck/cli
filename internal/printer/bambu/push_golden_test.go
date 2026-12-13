package bambu

import (
	"encoding/json"
	"reflect"
	"testing"
)

// jsonValue is v as JSON decodes it, so Go's commands and Python's compare
// as the printer reads them.
func jsonValue(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPushGolden compares the tray writes with what Python 1.6.13's
// pushes_for writes for each case of testdata/ams/push.json
// (parity/ams.py writes both).
func TestPushGolden(t *testing.T) {
	var cases []struct {
		Name    string           `json:"name"`
		Reports []map[string]any `json:"reports"`
		Slots   []map[string]any `json:"slots"`
		PushK   bool             `json:"push_k"`
	}
	readGolden(t, "../../../testdata/ams/push.json", &cases)
	var golden []struct {
		Name   string `json:"name"`
		Pushes []any  `json:"pushes"`
	}
	readGolden(t, "../../../testdata/golden/ams/push.json", &golden)
	if len(cases) == 0 || len(cases) != len(golden) {
		t.Fatalf("%d cases, %d goldens", len(cases), len(golden))
	}
	for i, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			st := NewState()
			for _, msg := range c.Reports {
				st.Apply(msg)
			}
			got := []any{}
			for _, p := range st.Pushes(c.Slots, c.PushK) {
				got = append(got, []any{p.Slot, p.Command})
			}
			want := golden[i].Pushes
			if want == nil {
				want = []any{}
			}
			if g := jsonValue(t, got); !reflect.DeepEqual(g, want) {
				t.Errorf("pushes differ from Python's\n got: %v\nwant: %v", g, want)
			}
		})
	}
}

// TestRefusalGolden compares the sentence for a refused write with Python's
// report_refusals.
func TestRefusalGolden(t *testing.T) {
	var replies []map[string]any
	readGolden(t, "../../../testdata/ams/replies.json", &replies)
	var golden []string
	readGolden(t, "../../../testdata/golden/ams/refusals.json", &golden)
	if len(replies) == 0 || len(replies) != len(golden) {
		t.Fatalf("%d replies, %d goldens", len(replies), len(golden))
	}
	for i, msg := range replies {
		if got := Refusal(msg); got != golden[i] {
			t.Errorf("reply %d: %q, want %q", i, got, golden[i])
		}
	}
}
