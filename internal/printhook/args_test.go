package printhook

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestArgumentsInAnyOrder(t *testing.T) {
	cases := map[string]struct {
		args []string
		want Options
	}{
		"the slicer's call":    {[]string{"/tmp/a.gcode"}, Options{GCode: "/tmp/a.gcode"}},
		"flags after the path": {[]string{"/tmp/a.gcode", "--dry-run"}, Options{GCode: "/tmp/a.gcode", DryRun: true}},
		"flags before":         {[]string{"--flush", "/tmp/a.gcode"}, Options{GCode: "/tmp/a.gcode", Flush: true}},
		"server with =":        {[]string{"--server=https://api.example", "--link"}, Options{Server: "https://api.example", Link: true}},
		"server spaced":        {[]string{"--server", "https://api.example", "a.gcode"}, Options{Server: "https://api.example", GCode: "a.gcode"}},
		"preview":              {[]string{"a.gcode", "--preview", "out.png"}, Options{GCode: "a.gcode", Preview: "out.png"}},
		"a path like a flag":   {[]string{"--", "-odd.gcode"}, Options{GCode: "-odd.gcode"}},
		"listen":               {[]string{"--listen"}, Options{Listen: true}},
	}
	for name, c := range cases {
		got, err := ParseArgs(c.args)
		if err != nil || got != c.want {
			t.Errorf("%s: ParseArgs(%q) = %+v, %v; want %+v", name, c.args, got, err, c.want)
		}
	}
}

func TestBadArgumentsAreUsageErrors(t *testing.T) {
	for _, args := range [][]string{
		{"--nope", "a.gcode"},
		{"a.gcode", "b.gcode"},
		{"--server"},
		{"--link=yes"},
		{"--link", "--dry-run"},
		{"--dry-run", "--listen", "--server", "https://api.example"},
	} {
		if _, err := ParseArgs(args); err == nil || errors.Is(err, errHelp) {
			t.Errorf("ParseArgs(%q) = %v, want a usage error", args, err)
		}
	}
	if _, err := ParseArgs([]string{"-h"}); !errors.Is(err, errHelp) {
		t.Errorf("-h gave %v", err)
	}
}

func TestAPathIsSeenEvenWhenTheArgumentsDoNotParse(t *testing.T) {
	slice := filepath.Join(t.TempDir(), "plate.gcode")
	if err := os.WriteFile(slice, []byte("G28\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing.gcode")
	yes := [][]string{
		{"/tmp/a.gcode"}, {"/tmp/a.gcode", "--bogus"}, {"--bogus", slice}, {"--", "-odd.gcode"},
		{"--server", "x", "a.gcode"}, {"--dry-run", "a.gcode"}, {"--server=x", "a.gcode"},
	}
	no := [][]string{
		{}, {"--bogus"}, {"--server", "x"}, {"--link"}, {"--config", "c.json"},
		{"--unknown", "foo"}, {"--bogus", missing}, {"--"},
	}
	for _, args := range yes {
		if !PathGiven(args) {
			t.Errorf("PathGiven(%q) = false", args)
		}
	}
	for _, args := range no {
		if PathGiven(args) {
			t.Errorf("PathGiven(%q) = true", args)
		}
	}
}
