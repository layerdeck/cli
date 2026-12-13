package tui

import (
	"regexp"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/style"
)

// colourCode is an SGR sequence that sets a colour (30-49, 90-107).
var colourCode = regexp.MustCompile(`\x1b\[(?:[0-9]+;)*(?:3[0-9]|4[0-9]|9[0-7]|10[0-7])(?:;[0-9]+)*m`)

var tabNames = []string{"Overview", "Printers", "History", "Outbox", "Settings"}

func TestColourOffWritesNoEscapeAndKeepsTheLayout(t *testing.T) {
	plain, coloured := NewStyles(false), NewStyles(true)
	tabs := Tabs{Names: tabNames, Active: 1}
	a, b := tabs.View(plain, 80), tabs.View(coloured, 80)
	if colourCode.MatchString(a) {
		t.Errorf("no colour still writes a colour: %q", a)
	}
	if ansi.Strip(b) != ansi.Strip(a) {
		t.Errorf("colour changes the layout:\n%q\n%q", ansi.Strip(b), ansi.Strip(a))
	}
	if plain.Tone(style.Bad, "x") != "x" || plain.Mark(style.Good) != "●" {
		t.Errorf("plain tone or mark: %q %q", plain.Tone(style.Bad, "x"), plain.Mark(style.Good))
	}
}

// The selected tab is shown by its background (reverse video without
// colour), never by bold or by a wider label: every tab keeps its width
// whichever one is selected.
func TestTheSelectedTabKeepsEveryTabInPlace(t *testing.T) {
	s := NewStyles(true)
	first := Tabs{Names: tabNames, Active: 0}.View(s, 80)
	last := Tabs{Names: tabNames, Active: 4}.View(s, 80)
	if ansi.Strip(first) != ansi.Strip(last) {
		t.Errorf("moving the selection moved the tabs:\n%q\n%q", ansi.Strip(first), ansi.Strip(last))
	}
	if strings.Contains(first, "\x1b[1m") || strings.Contains(first, ";1m") {
		t.Errorf("the selected tab is bold: %q", first)
	}
	if !strings.Contains(NewStyles(false).TabActive.Render("x"), "\x1b[7m") {
		t.Error("without colour the selected tab is not in reverse video")
	}
}

func TestTabsWrapToTheWidthAndANumberSelectsThem(t *testing.T) {
	tabs := Tabs{Names: tabNames}
	view := tabs.View(NewStyles(false), 40)
	lines := strings.Split(view, "\n")
	if len(lines) != 2 {
		t.Fatalf("at 40 columns the tabs take %d lines:\n%s", len(lines), view)
	}
	for _, l := range lines {
		if ansi.StringWidth(l) > 40 {
			t.Errorf("line wider than 40: %q", l)
		}
	}
	if one := strings.Split(tabs.View(NewStyles(false), 120), "\n"); len(one) != 1 {
		t.Errorf("at 120 columns the tabs wrap: %q", one)
	}
	for _, name := range tabNames {
		if !strings.Contains(view, name) {
			t.Errorf("%s is missing at 40 columns:\n%s", name, view)
		}
	}
	tabs.Next()
	tabs.Prev()
	tabs.Prev()
	if tabs.Active != 4 {
		t.Errorf("Prev from the first tab goes to %d, want the last", tabs.Active)
	}
}

func TestAClickOnATabFindsIt(t *testing.T) {
	tabs := Tabs{Names: tabNames}
	view := tabs.View(NewStyles(false), 40)
	lines := strings.Split(view, "\n")
	for i, name := range tabNames {
		for y, line := range lines {
			x := strings.Index(line, name)
			if x < 0 {
				continue
			}
			x = ansi.StringWidth(line[:x])
			if got, ok := tabs.At(40, x, y); !ok || got != i {
				t.Errorf("click on %s at %d,%d found %d %v", name, x, y, got, ok)
			}
		}
	}
	if _, ok := tabs.At(40, 39, 0); ok {
		t.Error("a click past the last tab found one")
	}
}

func TestHelpWrapsBetweenKeys(t *testing.T) {
	keys := []Key{{"tab", "next tab"}, {"↑↓", "move"}, {"enter", "open"}, {"r", "refresh"}, {"q", "quit"}}
	wide := Help(NewStyles(false), 120, keys...)
	if strings.Contains(wide, "\n") || !strings.Contains(wide, "tab next tab · ↑↓ move") {
		t.Errorf("wide help: %q", wide)
	}
	narrow := Help(NewStyles(false), 24, keys...)
	for _, l := range strings.Split(narrow, "\n") {
		if ansi.StringWidth(l) > 24 {
			t.Errorf("help line wider than 24: %q", l)
		}
		if strings.HasPrefix(l, " ") || strings.HasPrefix(l, "·") {
			t.Errorf("help line starts with a gap or a dot: %q", l)
		}
	}
}

func TestTableFitsItsColumnsOrStacksItsRows(t *testing.T) {
	table := Table{
		Columns: []Column{{Title: "TITLE", Min: 8, Grow: true}, {Title: "PRINTER", Min: 7}, {Title: "GRAMS", Min: 5, Right: true}},
		Rows: [][]string{
			{"benchy", "Bench", "12.5"},
			{"a very long title that cannot fit at all", "Workshop P1S", "240"},
		},
		Selected: 1,
	}
	s := NewStyles(false)
	wide := table.View(s, 60)
	lines := strings.Split(ansi.Strip(wide), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "  TITLE") {
		t.Fatalf("wide table:\n%s", wide)
	}
	for _, l := range lines {
		if ansi.StringWidth(l) > 60 {
			t.Errorf("row wider than 60: %q", l)
		}
	}
	if !strings.Contains(lines[2], "…") || !strings.HasPrefix(lines[2], "▸ ") {
		t.Errorf("the long, selected row is not cut and marked: %q", lines[2])
	}
	if !strings.HasSuffix(strings.TrimRight(lines[1], " "), " 12.5") {
		t.Errorf("grams are not on the right: %q", lines[1])
	}
	narrow := table.View(s, 20)
	if strings.Contains(narrow, "TITLE") {
		t.Errorf("a stacked table keeps its header:\n%s", narrow)
	}
	for _, l := range strings.Split(ansi.Strip(narrow), "\n") {
		if ansi.StringWidth(l) > 20 {
			t.Errorf("stacked line wider than 20: %q", l)
		}
	}
	table.Columns[2].Label = "grams"
	narrow = table.View(s, 20)
	if !strings.Contains(narrow, "Bench · grams 12.5") {
		t.Errorf("the stacked row does not carry its other columns:\n%s", narrow)
	}
	inline := Table{Columns: []Column{{Title: "SETTING", Min: 8}, {Title: "VALUE", Min: 30}},
		Rows: [][]string{{"Server", "api.layerdeck.net"}, {"Config", "/home/me/.config/layerdeck/config.v2.json"}}, Selected: -1, Inline: true}
	want := "  Server    api.layerdeck.net\n  Config    /home/me/.config/\n            layerdeck/config.\n            v2.json"
	if got := inline.View(s, 29); got != want {
		t.Errorf("an inline stacked table:\n%s\nwant\n%s", got, want)
	}
	inline.Selected = 1
	for i, l := range strings.Split(ansi.Strip(inline.View(s, 29)), "\n")[1:] {
		if ansi.StringWidth(l) != 29 {
			t.Errorf("selected stacked line %d is %d wide, not the table's 29: %q", i+1, ansi.StringWidth(l), l)
		}
	}
	if got := inline.RowAt(29, 3); got != 1 {
		t.Errorf("inline RowAt(line 3) = %d, want 1", got)
	}
	if got := table.RowAt(60, 2); got != 1 {
		t.Errorf("RowAt(line 2) = %d, want 1", got)
	}
	if got := table.RowAt(20, 0); got != 0 {
		t.Errorf("stacked RowAt(line 0) = %d, want 0", got)
	}
	if got := (Table{Columns: table.Columns}).View(s, 60); !strings.Contains(got, "TITLE") {
		t.Errorf("an empty table: %q", got)
	}
}

func TestFrameClipsAroundTheFocus(t *testing.T) {
	body := make([]string, 30)
	for i := range body {
		body[i] = strings.Repeat("x", i%7)
	}
	got := Clip(body, 10, 25)
	if len(got) != 10 || got[len(got)-1] != body[25] {
		t.Errorf("Clip kept %d lines ending %q", len(got), got[len(got)-1])
	}
	if got := Clip(body[:3], 10, 0); len(got) != 3 {
		t.Errorf("Clip of a short body: %d lines", len(got))
	}
}
