// Package style dresses what a person reads in a terminal: status and
// doctor get symbols, relative times and colour there. Anything else (a
// pipe, a file, a log, a test) gets the plain text, unchanged, so scripts
// and logs read the same as before. Colour follows https://no-color.org:
// a non-empty NO_COLOR, or TERM=dumb, turns it off, never the layout.
package style

import (
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/layerdeck/cli/internal/launch"
)

// Style says whether the output is a terminal, and whether it takes colour.
type Style struct {
	terminal bool
	color    bool
}

// Plain is the style of a pipe, a file or a test: no symbols, no colour.
var Plain = Style{}

// Terminal is a terminal's style, with or without colour; for tests.
func Terminal(color bool) Style { return Style{terminal: true, color: color} }

// For is the style for w: a terminal's when w is one, with colour unless
// NO_COLOR is set to anything or TERM is dumb, or the console cannot show
// it (an old Windows console).
func For(w io.Writer, getenv func(string) string) Style {
	f, ok := w.(*os.File)
	if !ok || !launch.IsTerminal(f) {
		return Plain
	}
	color := getenv("NO_COLOR") == "" && getenv("TERM") != "dumb" && enableColor(f)
	return Style{terminal: true, color: color}
}

// IsTerminal is whether the output is a terminal, so the dressed layout.
func (s Style) IsTerminal() bool { return s.terminal }

// HasColor is whether the output takes colour: a terminal, with no
// NO_COLOR and a TERM that is not dumb.
func (s Style) HasColor() bool { return s.color }

// Level is how a line came out; it picks its symbol and colour.
type Level int

const (
	Good Level = iota
	Info
	Warn
	Bad
)

// Mark is the level's symbol, coloured: a dot for a part's state.
func (s Style) Mark(l Level) string {
	switch l {
	case Good:
		return s.Green("●")
	case Warn:
		return s.Yellow("●")
	case Bad:
		return s.Red("●")
	}
	return s.Dim("○")
}

// Check is the level's symbol for a check: ✓, !, ✗, or i for a note.
func (s Style) Check(l Level) string {
	switch l {
	case Good:
		return s.Green("✓")
	case Warn:
		return s.Yellow("!")
	case Bad:
		return s.Red("✗")
	}
	return s.Cyan("i")
}

// Tone colours text by level: green, yellow, red, or as it is for Info.
func (s Style) Tone(l Level, text string) string {
	switch l {
	case Good:
		return s.Green(text)
	case Warn:
		return s.Yellow(text)
	case Bad:
		return s.Red(text)
	}
	return text
}

func (s Style) Bold(text string) string   { return s.sgr("1", text) }
func (s Style) Dim(text string) string    { return s.sgr("2", text) }
func (s Style) Red(text string) string    { return s.sgr("31", text) }
func (s Style) Green(text string) string  { return s.sgr("32", text) }
func (s Style) Yellow(text string) string { return s.sgr("33", text) }
func (s Style) Cyan(text string) string   { return s.sgr("36", text) }

func (s Style) sgr(code, text string) string {
	if !s.color || text == "" {
		return text
	}
	return "\x1b[" + code + "m" + text + "\x1b[0m"
}

// Pad is text padded with spaces to width runes, measured before colour
// is added, so columns line up whether or not the text is coloured.
func Pad(text string, width int) string {
	n := len([]rune(text))
	if n >= width {
		return text
	}
	return text + strings.Repeat(" ", width-n)
}

// Capital is text with its first letter in capitals: a clause that starts
// a sentence after a full stop, or a line after a mark.
func Capital(text string) string {
	r, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return text
	}
	return string(unicode.ToUpper(r)) + text[size:]
}
