package pyfmt

import (
	"math"
	"reflect"
	"testing"
)

// Every expected value here is what CPython 3.12 prints.
func TestRoundIsCorrectlyRoundedHalfToEven(t *testing.T) {
	cases := []struct {
		x    float64
		n    int
		want float64
	}{
		{0.105, 2, 0.1},  // 0.105 is 0.10499999999999999611...
		{2.675, 2, 2.67}, // the documented surprise
		{0.125, 2, 0.12}, // an exact tie goes to even
		{0.375, 2, 0.38}, // an exact tie goes to even
		{1.0005, 3, 1.0}, // 1.0005 is 1.00049999999999994493...
		{7.884999, 2, 7.88},
		{1000.005, 2, 1000.0}, // 1000.005 is 1000.00499999999999545...
	}
	for _, c := range cases {
		if got := Round(c.x, c.n); got != c.want {
			t.Errorf("Round(%v, %d) = %v, want %v", c.x, c.n, got, c.want)
		}
	}
	if got := Round(-0.004, 2); got != 0 || !math.Signbit(got) {
		t.Errorf("Round(-0.004, 2) = %v, want -0.0", got)
	}
}

func TestSumIsCompensatedLikeCPython312(t *testing.T) {
	tenths := []float64{0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1}
	if got := Sum(tenths); got != 1.0 {
		t.Errorf("Sum(ten 0.1s) = %v, want 1.0 (a plain loop gives 0.9999999999999999)", got)
	}
	if got := Sum([]float64{1e100, 1.0, -1e100}); got != 1.0 {
		t.Errorf("Sum(1e100, 1, -1e100) = %v, want 1.0", got)
	}
	if got := Sum(nil); got != 0 {
		t.Errorf("Sum(nil) = %v, want 0", got)
	}
}

func TestSplitLinesUsesEveryPythonLineBoundary(t *testing.T) {
	got := SplitLines("a\nb\r\nc\rd\ve\x1cf\u2028g\u0085h\n")
	want := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SplitLines = %q, want %q", got, want)
	}
	if got := SplitLines("x\n\n"); !reflect.DeepEqual(got, []string{"x", ""}) {
		t.Errorf("SplitLines(x, blank) = %q", got)
	}
	if got := SplitLines(""); len(got) != 0 {
		t.Errorf("SplitLines(\"\") = %q, want none", got)
	}
}

func TestStripRemovesWhatPythonCallsWhitespace(t *testing.T) {
	cases := map[string]string{
		" \tab \n":      "ab",
		"\x1c a \x1f":   "a",
		"\u00A0x\u3000": "x",
		"\"quoted\"":    "\"quoted\"",
	}
	for in, want := range cases {
		if got := Strip(in); got != want {
			t.Errorf("Strip(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDecodeReplacesEachMaximalSubpartLikeCPython(t *testing.T) {
	// The right-hand sides are what CPython 3.12+ prints for
	// raw.decode("utf-8", errors="replace").
	cases := map[string]string{
		"a\xff\xfeb":       "a\uFFFD\uFFFDb",
		"\xe2\x82":         "\uFFFD", // a truncated three-byte sequence is one
		"\xe2\x82x":        "\uFFFDx",
		"\xf0\x9f\x98!":    "\uFFFD!",
		"\xed\xa0\x80":     "\uFFFD\uFFFD\uFFFD", // a surrogate is three
		"\xc0\xaf":         "\uFFFD\uFFFD",
		"\xe0\x80\x80":     "\uFFFD\uFFFD\uFFFD",
		"\xf4\x90\x80\x80": "\uFFFD\uFFFD\uFFFD\uFFFD",
		"\xe2\x82\xac\xe2": "\u20AC\uFFFD",
		"\xc3":             "\uFFFD",
		"°C":               "°C",
	}
	for in, want := range cases {
		if got := Decode([]byte(in)); got != want {
			t.Errorf("Decode(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseFloatAcceptsWhatPythonFloatAccepts(t *testing.T) {
	// Every value here is what CPython's float() returns for the same text.
	good := map[string]float64{
		"1.5": 1.5, " 2 ": 2, "-0.4": -0.4, "1e3": 1000, ".5": 0.5, "1.": 1,
		"1_000":           1000, // "_" between digits
		"1e1_0":           1e10,
		"\u0661\u0662":    12, // Arabic-Indic digits
		"\u0661.\u0665":   1.5,
		"\u0661_\u0662":   12,
		"\u00A01.5\u3000": 1.5, // non-ASCII spaces around it
		"Infinity":        math.Inf(1),
		"inF":             math.Inf(1),
		"1e400":           math.Inf(1), // past the range: inf, not an error
		"-1e400":          math.Inf(-1),
		"1e-400":          0,
	}
	for in, want := range good {
		got, err := ParseFloat(in)
		if err != nil || got != want {
			t.Errorf("ParseFloat(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"nan", "-nan", "+NaN"} {
		if got, err := ParseFloat(in); err != nil || !math.IsNaN(got) {
			t.Errorf("ParseFloat(%q) = %v, %v; want NaN", in, got, err)
		}
	}
	bad := []string{
		"", "abc", "0x1p-2", "1,5", "1__0", "_1", "1_", "1_.5", "nan_",
		"\x1c2\x1f", // str.strip() removes these, float() does not
		"1\u20005",  // a non-ASCII space inside the number
		"1\u00B2",   // a superscript is a digit, not a decimal digit
	}
	for _, in := range bad {
		if _, err := ParseFloat(in); err == nil {
			t.Errorf("ParseFloat(%q) succeeded; Python's float() refuses it", in)
		}
	}
}

func TestCutCountsCodePointsLikePythonSlicing(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"Cube_plate_1", 4, "Cube"},
		{"Hase & Igel", 64, "Hase & Igel"},
		{"Ärger über Öl", 5, "Ärger"},
		{"🙂🙂🙂", 2, "🙂🙂"},
		{"", 3, ""},
		{"abc", 0, ""},
	} {
		if got := Cut(c.in, c.n); got != c.want {
			t.Errorf("Cut(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
