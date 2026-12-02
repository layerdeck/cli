package gcode

import (
	"math"
	"reflect"
	"sort"
	"testing"
)

func TestProfileIsCumulativeAndEndsAtTheSlicerTotal(t *testing.T) {
	if got := LayerProfile([]float64{1, 2, 1}, 8, 0, nil); !reflect.DeepEqual(got, []float64{2, 6, 8}) {
		t.Errorf("profile %v", got)
	}
}

func TestNoExtrusionMeansNoProfile(t *testing.T) {
	if got := LayerProfile([]float64{0, 0}, 5, 0, nil); got != nil {
		t.Errorf("profile %v, want nil", got)
	}
}

func TestTooManyLayersMeansNoProfile(t *testing.T) {
	raw := make([]float64, 20_002)
	for i := range raw {
		raw[i] = 1
	}
	if got := LayerProfile(raw, 5, 0, nil); got != nil {
		t.Errorf("profile of %d layers, want nil", len(got))
	}
}

func TestProfilePutsTheMissingGramsOnTheLoadLayers(t *testing.T) {
	// 0.5 g of toolpath on layers 1 and 2; the slicer says 2.0 g; loads on 0 and 2.
	if got := LayerProfile([]float64{0, 100, 100}, 2, 0.0025, []int{0, 2}); !reflect.DeepEqual(got, []float64{0.75, 1, 2}) {
		t.Errorf("profile %v", got)
	}
}

func TestProfileWithOneLoadPutsAllTheDeficitThere(t *testing.T) {
	if got := LayerProfile([]float64{0, 100, 100}, 2, 0.0025, []int{1}); !reflect.DeepEqual(got, []float64{0, 1.75, 2}) {
		t.Errorf("profile %v", got)
	}
}

func TestProfileEndsExactlyAtTheTotal(t *testing.T) {
	got := LayerProfile([]float64{0, 3, 3, 3}, 1, 0.1, []int{0, 1, 2})
	if got[len(got)-1] != 1 || !sort.Float64sAreSorted(got) {
		t.Errorf("profile %v", got)
	}
}

func TestProfileWithAThreeDecimalTotalNeverDecreases(t *testing.T) {
	// 2/5 and 5/5 of 0.105 g round to 0.04 and 0.11, while round(0.105, 2) is 0.1.
	if got := LayerProfile([]float64{2, 3, 0}, 0.105, 0, nil); !reflect.DeepEqual(got, []float64{0.04, 0.11, 0.11}) {
		t.Errorf("profile %v", got)
	}
}

func TestProfileFallsBackToScalingWithoutLoadsOrSize(t *testing.T) {
	if got := LayerProfile([]float64{1, 3}, 4, 0.0025, nil); !reflect.DeepEqual(got, []float64{1, 4}) {
		t.Errorf("no loads: %v", got)
	}
	if got := LayerProfile([]float64{1, 3}, 4, 0, []int{1}); !reflect.DeepEqual(got, []float64{1, 4}) {
		t.Errorf("no size: %v", got)
	}
}

func TestProfileWithAToolpathHeavierThanTheTotalIsScaled(t *testing.T) {
	// 400 mm x 0.0025 = 1.0 g of toolpath against 0.5 g: no deficit to place.
	if got := LayerProfile([]float64{100, 300}, 0.5, 0.0025, []int{0}); !reflect.DeepEqual(got, []float64{0.12, 0.5}) {
		t.Errorf("profile %v", got)
	}
}

func TestGramsPerMMNeedsDiameterAndDensityForTheSlot(t *testing.T) {
	info := Info{Flush: map[string]string{"filament_diameter": "1.75,1.75", "filament_density": "1.27,1.28"}}
	if g, ok := GramsPerMM(info, 1); !ok || math.Abs(g-0.0030785) > 1e-6 {
		t.Errorf("slot 1: %v %v", g, ok)
	}
	if _, ok := GramsPerMM(info, 2); ok {
		t.Error("slot 2 has no size")
	}
	if _, ok := GramsPerMM(Info{Flush: map[string]string{"filament_density": "1.27"}}, 0); ok {
		t.Error("no diameter")
	}
	if _, ok := GramsPerMM(Info{Flush: map[string]string{"filament_diameter": "0", "filament_density": "1"}}, 0); ok {
		t.Error("a zero diameter")
	}
}

func TestTheRecordedToolpathAloneFallsShortOfTheSlicerTotal(t *testing.T) {
	// Why the purge needs placing: slot 1's G1 E lines are about a third of its grams.
	path := fixturePath("bambu_studio_full_small.gcode")
	info, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	s := mustScan(t, path)
	g, ok := GramsPerMM(info, 1)
	if !ok {
		t.Fatal("the fixture gives slot 1's size")
	}
	sum := 0.0
	for _, mm := range s.Raw[1] {
		sum += mm
	}
	if sum*g >= info.FilamentUsedG[1]*0.5 {
		t.Errorf("toolpath %.3f g against %.3f g", sum*g, info.FilamentUsedG[1])
	}
}
