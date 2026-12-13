package style

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"
)

func TestAPipeIsPlainAndNoColorKeepsTheLayout(t *testing.T) {
	if s := For(&bytes.Buffer{}, func(string) string { return "" }); s.IsTerminal() || s.Green("x") != "x" {
		t.Errorf("a buffer got %+v", s)
	}
	if Terminal(false).HasColor() || !Terminal(true).HasColor() || Plain.HasColor() {
		t.Error("HasColor does not follow the style")
	}
	if got := Terminal(false).Red("x"); got != "x" {
		t.Errorf("no colour: %q", got)
	}
	if got := Terminal(true).Red("x"); got != "\x1b[31mx\x1b[0m" {
		t.Errorf("colour: %q", got)
	}
}

func TestPadMeasuresRunesNotBytes(t *testing.T) {
	if got := Pad("✓a", 4); got != "✓a  " {
		t.Errorf("Pad = %q", got)
	}
	if got := Pad("longer", 3); got != "longer" {
		t.Errorf("Pad = %q", got)
	}
}

func TestDurationShowsTwoUnits(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:                   "0s",
		45 * time.Second:               "45s",
		12*time.Minute + 5*time.Second: "12m",
		3*time.Hour + 5*time.Minute:    "3h 5m",
		2 * time.Hour:                  "2h",
		52 * time.Hour:                 "2d 4h",
	} {
		if got := Duration(d); got != want {
			t.Errorf("Duration(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestAgoAndUntilFallBackOnABadTime(t *testing.T) {
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	if got := Ago("2026-12-13T07:48:00Z", now); got != "12m" {
		t.Errorf("Ago = %q", got)
	}
	if got := Until("2026-12-13T08:00:30Z", now); got != "30s" {
		t.Errorf("Until = %q", got)
	}
	if got := Until("2026-12-13T07:00:00Z", now); got != "now" {
		t.Errorf("Until past = %q", got)
	}
	if Ago("soon", now) != "" || Until("", now) != "" {
		t.Error("a bad time gave a duration")
	}
}

func TestHomeInShortensEveryPathUnderHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "me")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	sep := string(filepath.Separator)
	in := "state in " + filepath.Join(home, ".local", "state") + ", not " + home + "ta"
	want := "state in ~" + sep + filepath.Join(".local", "state") + ", not " + home + "ta"
	if got := HomeIn(in); got != want {
		t.Errorf("HomeIn = %q, want %q", got, want)
	}
	if got, want := Home(filepath.Join(home, ".config", "x")), "~"+sep+filepath.Join(".config", "x"); got != want {
		t.Errorf("Home = %q, want %q", got, want)
	}
}
