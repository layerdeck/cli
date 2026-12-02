package printhook

import (
	"encoding/json"
	"math"
	"testing"
)

func TestFloatsAreWrittenAsPythonsRepr(t *testing.T) {
	cases := map[float64]string{
		0: "0.0", 1: "1.0", math.Copysign(0, -1): "-0.0", 100: "100.0", 7.65: "7.65", 0.1: "0.1",
		1.0 / 3: "0.3333333333333333", 0.0001: "0.0001", 1e-05: "1e-05", 2.5e-07: "2.5e-07",
		1234567890123456: "1234567890123456.0", 1e16: "1e+16", 12345678901234567: "1.2345678901234568e+16",
		1e22: "1e+22", 1.5e300: "1.5e+300", 123456789.123: "123456789.123",
		math.Inf(1): "Infinity", math.Inf(-1): "-Infinity",
	}
	for f, want := range cases {
		if got := string(Encode(f)); got != want {
			t.Errorf("Encode(%v) = %s, want %s", f, got, want)
		}
	}
	if got := string(Encode(math.NaN())); got != "NaN" {
		t.Errorf("Encode(NaN) = %s", got)
	}
}

func TestStringsAreEscapedAsEnsureASCIIDoes(t *testing.T) {
	in := "\u00e9 \u0662 \U0001F600 <&> \u2028 \x7f \x00 \b\f\n\r\t \" \\ /"
	want := `"\u00e9 \u0662 \ud83d\ude00 <&> \u2028 \u007f \u0000 \b\f\n\r\t \" \\ /"`
	if got := string(Encode(in)); got != want {
		t.Errorf("Encode(%q)\n got %s\nwant %s", in, got, want)
	}
}

type sample struct {
	Name  string          `json:"name"`
	Slot  int             `json:"slot"`
	Grams []float64       `json:"layer_g,omitempty"`
	Size  float64         `json:"nozzle_diameter_mm,omitempty"`
	Next  *sample         `json:"next,omitempty"`
	Raw   json.RawMessage `json:"raw,omitempty"`
	Empty []int           `json:"empty"`
	skip  int
}

func TestStructsKeepTheirFieldOrderAndOmitEmpty(t *testing.T) {
	v := sample{Name: "a", Slot: 2, Grams: []float64{0, 1.5}, Next: &sample{Name: "b", Empty: []int{}}, Raw: json.RawMessage(`{"x":1.0}`), skip: 1}
	want := `{"name":"a","slot":2,"layer_g":[0.0,1.5],"next":{"name":"b","slot":0,"empty":[]},"raw":{"x":1.0},"empty":null}`
	if got := string(Encode(v)); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// json.dumps({"a": [1.0, {"b": "x"}], "c": [], "d": {}}, indent=2)
func TestEncodeIndentIsPythonsIndent2(t *testing.T) {
	type d struct{}
	v := struct {
		A []any `json:"a"`
		C []int `json:"c"`
		D d     `json:"d"`
	}{A: []any{1.0, map[string]string{"b": "x"}}, C: []int{}}
	want := "{\n  \"a\": [\n    1.0,\n    {\n      \"b\": \"x\"\n    }\n  ],\n  \"c\": [],\n  \"d\": {}\n}"
	if got := string(EncodeIndent(v)); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
