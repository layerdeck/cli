package gcode

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

func estimate(t *testing.T, path string) *FlushEstimate {
	t.Helper()
	info, err := Parse(path)
	if err != nil {
		t.Fatal(err)
	}
	return EstimateFlush(info, mustScan(t, path).Changes)
}

func TestGramsComeFromTheMatrixAndDensity(t *testing.T) {
	est := estimate(t, flushGCode(t, "T0\nT1\nT0\nT1\nT255\n", nil))
	want := 2*183*1.28/1000 + 635*1.27/1000
	if math.Abs(est.FlushG-want) > 0.0005 {
		t.Errorf("flush %v g, want %v", est.FlushG, want)
	}
	if math.Abs(est.TotalG-(7.65+7.88)) > 0.005 {
		t.Errorf("total %v g", est.TotalG)
	}
	var order [][2]int
	for _, p := range est.Pairs {
		order = append(order, [2]int{p.Source, p.Target})
	}
	if !reflect.DeepEqual(order, [][2]int{{1, 0}, {0, 1}}) {
		t.Errorf("pairs %v, want the costliest first", order)
	}
	text := FormatFlush(est)
	for _, want := range []string{"goes to purging", "an upper bound", "Flush into infill is off"} {
		if !strings.Contains(text, want) {
			t.Errorf("%q lacks %q", text, want)
		}
	}
}

func TestAHighMultiplierAndDarkerChangesAreAdvised(t *testing.T) {
	body := "T0\n" + strings.Repeat("T1\nT0\n", 20)
	est := estimate(t, flushGCode(t, body, func(tail string) string {
		return strings.Replace(tail, "flush_multiplier = 1\n", "flush_multiplier = 1.5\n", 1)
	}))
	if est.Multiplier != 1.5 {
		t.Fatalf("multiplier %v", est.Multiplier)
	}
	advice := strings.Join(est.Advice, " ")
	for _, want := range []string{"flush multiplier is 1.5", "to a darker colour"} {
		if !strings.Contains(advice, want) {
			t.Errorf("advice lacks %q: %s", want, advice)
		}
	}
}

func TestOneFilamentOrNoChangesGivesNoEstimate(t *testing.T) {
	est := estimate(t, flushGCode(t, "T0\nG1\n", nil))
	if got := FormatFlush(est); got != "flush estimate: no filament changes in this print" {
		t.Errorf("FormatFlush = %q", got)
	}
	if EstimateFlush(Info{FilamentType: []string{"PLA"}}, map[Change]int{{0, 1}: 3}) != nil {
		t.Error("one filament gave an estimate")
	}
	if got := FormatFlush(nil); !strings.HasPrefix(got, "flush estimate: not enough in the file") {
		t.Errorf("FormatFlush(nil) = %q", got)
	}
}

func TestTheFirstAdviceNamesTheCostliestChange(t *testing.T) {
	est := estimate(t, flushGCode(t, "T0\nT1\nT0\nT1\nT255\n", nil))
	want := "3 filament changes purge about 1.3 g. The costliest is 2 (PETG #161616) → 1 (PETG #FFFFFF): 1 × 635 mm³ = 0.8 g."
	if !strings.HasPrefix(est.Advice[0], want) {
		t.Errorf("first advice %q, want it to start %q", est.Advice[0], want)
	}
}

func TestAnInfiniteMultiplierIsSpelledAsPythonSpellsIt(t *testing.T) {
	// float("inf") parses in Python, which prints it as inf, not +Inf.
	est := estimate(t, flushGCode(t, "T0\nT1\nT0\nT1\nT255\n", func(tail string) string {
		return strings.Replace(tail, "flush_multiplier = 1\n", "flush_multiplier = inf\n", 1)
	}))
	text := FormatFlush(est)
	if !strings.Contains(text, "about inf g goes to purging") || !strings.Contains(text, "The flush multiplier is inf.") {
		t.Errorf("text %q", text)
	}
	if strings.Contains(text, "Inf") {
		t.Errorf("Go's spelling leaked into %q", text)
	}
}
