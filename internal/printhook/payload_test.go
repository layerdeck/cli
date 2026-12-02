package printhook

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/gcode"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/pyfmt"
)

func fixturePath(name string) string { return filepath.Join("..", "..", "testdata", name) }

func writeGCode(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "layers.gcode")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// flushGCode is the recorded Bambu tail with tool changes in front of it.
func flushGCode(t *testing.T, body string) string {
	t.Helper()
	tail, err := os.ReadFile(fixturePath("bambu_studio_tail.gcode"))
	if err != nil {
		t.Fatal(err)
	}
	return writeGCode(t, "; HEADER_BLOCK_START\nG28\n"+body+string(tail))
}

func mustBuild(t *testing.T, path string) (Body, *gcode.FlushEstimate) {
	t.Helper()
	t.Setenv("SLIC3R_PP_OUTPUT_NAME", "")
	body, est, err := Build(path)
	if err != nil {
		t.Fatal(err)
	}
	return body, est
}

type sidecar struct {
	FilamentUsedG  []float64      `json:"filament_used_g"`
	FilamentVendor []string       `json:"filament_vendor"`
	TotalLayers    int            `json:"total_layers"`
	FirstLayer     map[string]int `json:"first_layer"`
}

func loadSidecar(t *testing.T, name string) sidecar {
	t.Helper()
	raw, err := os.ReadFile(fixturePath(name + ".expected.json"))
	if err != nil {
		t.Fatal(err)
	}
	var s sidecar
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func usedSlots(grams []float64) [][2]float64 {
	var out [][2]float64
	for i, g := range grams {
		if g > 0 {
			out = append(out, [2]float64{float64(i), g})
		}
	}
	return out
}

func slotsOf(cons []Consumption) [][2]float64 {
	var out [][2]float64
	for _, c := range cons {
		out = append(out, [2]float64{float64(c.Slot), c.EstimatedG})
	}
	return out
}

func bySlot(t *testing.T, body Body, slot int) Consumption {
	t.Helper()
	for _, c := range body.Consumptions {
		if c.Slot == slot {
			return c
		}
	}
	t.Fatalf("no consumption for slot %d", slot)
	return Consumption{}
}

func TestConsumptionsSkipUnusedSlots(t *testing.T) {
	want := loadSidecar(t, "bambu_studio_tail")
	body, _ := mustBuild(t, fixturePath("bambu_studio_tail.gcode"))
	if !reflect.DeepEqual(slotsOf(body.Consumptions), usedSlots(want.FilamentUsedG)) {
		t.Errorf("consumptions %v", slotsOf(body.Consumptions))
	}
	for _, c := range body.Consumptions {
		if c.Filament.Vendor != want.FilamentVendor[c.Slot] {
			t.Errorf("slot %d vendor %q", c.Slot, c.Filament.Vendor)
		}
	}
}

func TestChainFlatSlotNumbering(t *testing.T) {
	path := fixturePath("bambu_studio_chain_tail.gcode")
	if _, err := os.Stat(path); err != nil {
		t.Skip("bambu_studio_chain_tail.gcode has not been recorded yet (a slice from two chained AMS units; testdata/README.md)")
	}
	want := loadSidecar(t, "bambu_studio_chain_tail")
	body, _ := mustBuild(t, path)
	second := false
	for i, g := range want.FilamentUsedG {
		second = second || (i >= 4 && g > 0)
	}
	if !second {
		t.Fatal("the chain fixture must use a filament at flat index 4 or more")
	}
	if !reflect.DeepEqual(slotsOf(body.Consumptions), usedSlots(want.FilamentUsedG)) {
		t.Errorf("consumptions %v: slots must be flat, never unit-local 0-3", slotsOf(body.Consumptions))
	}
}

func TestTheRecordedSlicesLayerProfiles(t *testing.T) {
	want := loadSidecar(t, "bambu_studio_full_small")
	body, _ := mustBuild(t, fixturePath("bambu_studio_full_small.gcode"))
	if !reflect.DeepEqual([]int{body.Consumptions[0].Slot, body.Consumptions[1].Slot}, []int{0, 1}) || len(body.Consumptions) != 2 {
		t.Fatalf("slots %v", slotsOf(body.Consumptions))
	}
	for _, c := range body.Consumptions {
		prof := c.LayerG
		if len(prof) != want.TotalLayers+1 {
			t.Errorf("slot %d: %d layers, want %d", c.Slot, len(prof), want.TotalLayers+1)
		}
		if !sort.Float64sAreSorted(prof) {
			t.Errorf("slot %d profile decreases", c.Slot)
		}
		if math.Abs(prof[len(prof)-1]-c.EstimatedG) >= 0.005 {
			t.Errorf("slot %d ends at %v, not %v", c.Slot, prof[len(prof)-1], c.EstimatedG)
		}
		first := 0
		for first < len(prof) && prof[first] <= 0 {
			first++
		}
		if first > want.FirstLayer[strconv.Itoa(c.Slot)] {
			t.Errorf("slot %d first grams on layer %d, after %d", c.Slot, first, want.FirstLayer[strconv.Itoa(c.Slot)])
		}
	}
}

func TestAFilamentThatStartsLateHasNoGramsBeforeItsLayer(t *testing.T) {
	want := loadSidecar(t, "bambu_studio_full_small")
	slot, layer := -1, 0
	for s, l := range want.FirstLayer {
		if l > layer {
			slot, _ = strconv.Atoi(s)
			layer = l
		}
	}
	body, _ := mustBuild(t, fixturePath("bambu_studio_full_small.gcode"))
	prof := bySlot(t, body, slot).LayerG
	for i := 0; i < layer; i++ {
		if prof[i] != 0 {
			t.Fatalf("slot %d has %v g on layer %d, before its first layer %d", slot, prof[i], i, layer)
		}
	}
	if prof[layer] <= 0 {
		t.Errorf("slot %d has nothing on its first layer", slot)
	}
}

func TestTheRecordedSliceChargesThePurgeToTheColourChange(t *testing.T) {
	body, _ := mustBuild(t, fixturePath("bambu_studio_full_small.gcode"))
	c := bySlot(t, body, 1)
	if c.LayerG[31]-c.LayerG[30] < c.EstimatedG/2 || c.LayerG[30] != 0 {
		t.Errorf("layers 30-31: %v %v of %v g", c.LayerG[30], c.LayerG[31], c.EstimatedG)
	}
}

func TestProfilesShareOneLayerAxis(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0, 2.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L2\nT1\nG1 E2\nM73 L3\nG1 E2\n"))
	if got := bySlot(t, body, 0).LayerG; !reflect.DeepEqual(got, []float64{0, 1, 1, 1}) {
		t.Errorf("slot 0 %v", got)
	}
	if got := bySlot(t, body, 1).LayerG; !reflect.DeepEqual(got, []float64{0, 0, 1, 2}) {
		t.Errorf("slot 1 %v", got)
	}
}

func TestATrailingLayerWithoutExtrusionKeepsTheProfileFlat(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L2\nG1 X5\nM73 L3\nG1 X6\n"))
	if got := body.Consumptions[0].LayerG; !reflect.DeepEqual(got, []float64{0, 1, 1, 1}) {
		t.Errorf("profile %v", got)
	}
}

func TestATrailingToolChangeWithoutExtrusionStaysOnTheAxis(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0, 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L2\nT1\nG1 E1\nM73 L3\nT0\n"))
	for _, c := range body.Consumptions {
		if len(c.LayerG) != 4 {
			t.Errorf("slot %d has %d layers, want 4", c.Slot, len(c.LayerG))
		}
	}
}

func TestAFilePastTheLayerCapSendsNoLayerG(t *testing.T) {
	path := writeGCode(t, "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L20001\nG1 E1\n")
	body, _ := mustBuild(t, path)
	scan, _ := gcode.ScanToolpath(path)
	if body.GCodeHash != scan.Hash {
		t.Error("the hash must still cover the whole file")
	}
	if len(body.Consumptions) != 1 || body.Consumptions[0].LayerG != nil {
		t.Errorf("consumptions %+v", body.Consumptions)
	}
}

func TestAFileAtTheLayerCapStillHasAProfile(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E1\nM73 L20000\nG1 E1\n"))
	if n := len(body.Consumptions[0].LayerG); n != 20001 {
		t.Errorf("%d layers", n)
	}
}

func TestThePurgeIsPlacedOnTheLayerWhereTheFilamentWasLoaded(t *testing.T) {
	// 100 mm of 1.75 mm filament at density 1 is 0.2405 g; the slicer says
	// 1.0 g, so the rest is the purge of the load before layer 1.
	body, _ := mustBuild(t, writeGCode(t, "; filament_diameter = 1.75\n; filament_density = 1\n; filament used [g] = 1.0\n"+
		"M83\nT0\nM73 L1\nG1 E10\nM73 L2\nM73 L3\nG1 E90\n"))
	prof := body.Consumptions[0].LayerG
	if len(prof) != 4 || prof[3] != 1.0 || math.Abs(prof[0]-0.76) >= 0.005 {
		t.Errorf("profile %v", prof)
	}
}

func TestWithoutFilamentSizeTheProfileIsScaled(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0\nM83\nM73 L1\nT0\nG1 E10\nM73 L2\nG1 E30\n"))
	if got := body.Consumptions[0].LayerG; !reflect.DeepEqual(got, []float64{0, 0.25, 1}) {
		t.Errorf("profile %v", got)
	}
}

func TestNoProfileWhenTheFileHasNoExtrusion(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "; filament used [g] = 1.0\nT0\nM73 L1\nG1 X1\n"))
	if body.Consumptions[0].LayerG != nil {
		t.Errorf("profile %v", body.Consumptions[0].LayerG)
	}
}

func TestThePayloadCarriesThePurgeEstimateAndLeavesTheGrams(t *testing.T) {
	path := flushGCode(t, "T0\nT1\nT0\nT1\nT255\n")
	body, est := mustBuild(t, path)
	if body.FlushG == nil || *body.FlushG != pyfmt.Round(est.FlushG, 2) {
		t.Errorf("flush_g %v", body.FlushG)
	}
	if body.FlushChanges == nil || *body.FlushChanges != 3 { // the unload (T255) is not a change
		t.Errorf("flush_changes %v", body.FlushChanges)
	}
	if got := []float64{body.Consumptions[0].EstimatedG, body.Consumptions[1].EstimatedG}; !reflect.DeepEqual(got, []float64{7.65, 7.88}) {
		t.Errorf("the slicer's grams changed: %v", got)
	}
	scan, _ := gcode.ScanToolpath(path)
	if body.GCodeHash != scan.Hash {
		t.Error("hash differs from the scan's")
	}
}

func TestNoFilamentChangeSendsNoPurgeEstimate(t *testing.T) {
	body, _ := mustBuild(t, flushGCode(t, "T0\nG1\n"))
	raw := string(Encode(body))
	if strings.Contains(raw, "flush_g") || strings.Contains(raw, "flush_changes") {
		t.Errorf("body %s", raw)
	}
}

func TestTheRecordedBambuSliceSendsADrawnPreview(t *testing.T) {
	body, _ := mustBuild(t, fixturePath("bambu_studio_full_small.gcode"))
	if body.Preview == nil || body.Preview.Kind != "rendered" || body.Preview.ContentType != "image/png" {
		t.Errorf("preview %+v", body.Preview)
	}
}

func TestTheBambuTempSliceIsNamedAfterItsObject(t *testing.T) {
	path := bambuTree(t, t.TempDir(), 0, nil, "", strp(modelSettings))
	t.Setenv("SLIC3R_PP_OUTPUT_NAME", path)
	body, _, err := Build(path)
	if err != nil {
		t.Fatal(err)
	}
	if body.ProjectName != "cutlery-organizer-front-right" || body.PlateName != "Plate 1" {
		t.Errorf("names %q, %q", body.ProjectName, body.PlateName)
	}
}

func TestSlicedAtIsLastAndOnlyWhenSet(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "G28\n"))
	if bytes.Contains(Encode(body), []byte("sliced_at")) {
		t.Error("Build must leave sliced_at to the hook")
	}
	body.SlicedAt = "2026-12-02T08:53:40Z"
	if raw := Encode(body); !bytes.HasSuffix(raw, []byte(`,"sliced_at":"2026-12-02T08:53:40Z"}`)) {
		t.Errorf("body %s", raw)
	}
}

// onePixelPNG is a valid 1x1 PNG.
const onePixelPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

func TestAnEmbeddedThumbnailIsSentAndNothingIsDrawn(t *testing.T) {
	head := "; HEADER_BLOCK_START\n; BambuStudio 02.09.02.62\n; HEADER_BLOCK_END\n\n" +
		"; thumbnail begin 1x1 96\n; " + onePixelPNG + "\n; thumbnail end\n;\n"
	ring := "M83\n; LAYER_CHANGE\n"
	for i := 0; i < 30; i++ {
		ring += "G1 X" + strconv.Itoa(i) + " Y0 E1\n"
	}
	body, _ := mustBuild(t, writeGCode(t, head+ring))
	if body.Preview == nil || body.Preview.Kind != "thumbnail" || body.Preview.DataB64 != onePixelPNG {
		t.Errorf("preview %+v", body.Preview)
	}
}

func TestTooLittleToDrawIsNoPreview(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "G1 X10 Y10 E1.0\nG1 X20 Y20 E2.0\n; filament used [g] = 1.0\n"))
	if body.Preview != nil {
		t.Errorf("preview %+v", body.Preview)
	}
}

func TestEncodeIsCompactAndConsumptionsAreAlwaysAList(t *testing.T) {
	body, _ := mustBuild(t, writeGCode(t, "G28\n"))
	raw := Encode(body)
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil || !bytes.Equal(compact.Bytes(), raw) {
		t.Errorf("not compact: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"consumptions":[]`)) {
		t.Errorf("consumptions not a list: %s", raw)
	}
	if bytes.Contains(raw, []byte("nozzle_diameter_mm")) {
		t.Errorf("a zero nozzle is sent: %s", raw)
	}
}

func TestABodyUnderTheCapIsSentAsItIs(t *testing.T) {
	body := Body{Consumptions: []Consumption{{Slot: 0, LayerG: []float64{0, 1}}}}
	if got := FitBody(body); !reflect.DeepEqual(got, body) {
		t.Errorf("FitBody changed %+v", got)
	}
}

func TestThePreviewIsDroppedBeforeTheLayerProfiles(t *testing.T) {
	var logs bytes.Buffer
	t.Cleanup(logx.SetOutput(&logs))
	body := Body{
		Consumptions: []Consumption{{Slot: 0, EstimatedG: 1, LayerG: []float64{0, 1}}},
		Preview:      &gcode.Preview{ContentType: "image/png", DataB64: strings.Repeat("A", MaxBodyBytes), Kind: "rendered"},
	}
	sent := FitBody(body)
	if sent.Preview != nil || !reflect.DeepEqual(sent.Consumptions, body.Consumptions) {
		t.Errorf("sent %+v", sent)
	}
	if body.Preview == nil {
		t.Error("the caller's body changed")
	}
	if !strings.Contains(logs.String(), "WARNING the print is") {
		t.Errorf("log %q", logs.String())
	}
}

func TestOverTheCapWithoutThePreviewBothAreDropped(t *testing.T) {
	var logs bytes.Buffer
	t.Cleanup(logx.SetOutput(&logs))
	profile := make([]float64, gcode.MaxProfileLayers+1)
	for i := range profile {
		profile[i] = float64(i)
	}
	var cons []Consumption
	for s := 0; s < 8; s++ {
		cons = append(cons, Consumption{Slot: s, EstimatedG: 1, LayerG: profile})
	}
	body := Body{Consumptions: cons, Preview: &gcode.Preview{ContentType: "image/png", DataB64: "AAAA", Kind: "rendered"}}
	// Python's fit_body on the same dict measures 1,192,206 bytes, then
	// 1,192,131 without the preview: every 1.0 is three bytes, not one.
	if n := len(Encode(body)); n != 1192206 {
		t.Fatalf("the body is %d bytes; Python's encode_body makes 1192206", n)
	}
	sent := FitBody(body)
	if sent.Preview != nil {
		t.Error("the preview was kept")
	}
	for _, c := range sent.Consumptions {
		if c.LayerG != nil {
			t.Fatal("a layer_g was kept")
		}
	}
	if n := len(Encode(sent)); n > MaxBodyBytes {
		t.Errorf("%d bytes", n)
	}
	if body.Consumptions[0].LayerG == nil {
		t.Error("the caller's consumptions changed")
	}
	for _, line := range []string{
		"WARNING the print is 1192206 bytes with its preview, over 900000: sending it without",
		"WARNING the print is 1192131 bytes with its layer profiles, over 900000: sending it without layer_g",
	} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("log %q lacks %q", logs.String(), line)
		}
	}
}

func TestTheBodyIsWrittenAsPythonWritesIt(t *testing.T) {
	grams := 0.5
	changes := 3
	body := Body{
		Source: "script", ProjectName: "Caf\u00e9 <b>", PlateName: "Plate 1",
		Consumptions:     []Consumption{{Slot: 0, EstimatedG: 7, Filament: Filament{Vendor: "Bambu Lab"}, LayerG: []float64{0, 3.5, 7}}},
		NozzleDiameterMM: 0.4, FlushG: &grams, FlushChanges: &changes,
	}
	want := `{"source":"script","gcode_hash":"","project_name":"Caf\u00e9 <b>","plate_name":"Plate 1","engine":"","slicer_version":"",` +
		`"printer_model":"","consumptions":[{"slot":0,"estimated_g":7.0,"filament":{"vendor":"Bambu Lab","name":"","type":"",` +
		`"colour_hex":""},"layer_g":[0.0,3.5,7.0]}],"nozzle_diameter_mm":0.4,"flush_g":0.5,"flush_changes":3}`
	if got := string(Encode(body)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
