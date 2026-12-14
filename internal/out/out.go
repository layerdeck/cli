// Package out writes a command's result lines, the one place their look is
// decided. In a terminal that takes colour each line starts with the
// status screen's mark (✓ done, ! needs you, ✗ failed, i a note), a command
// a person can run is coloured as the status screen colours one, a path is
// bold, and a failure's fix follows on a dim "Try:" line.
//
// Anywhere else the line is written exactly as the command gives it, with
// no mark, no escape sequence and no carriage return: a pipe, a file, a
// log, a test, NO_COLOR, TERM=dumb, CI, --plain, or an old Windows console.
// Scripts and the installers read those lines, so they stay as they were.
package out

import (
	"fmt"
	"io"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

// Out writes result lines to one stream.
type Out struct {
	w      io.Writer
	st     style.Style
	styled bool
}

// Dressed is whether output in style st takes marks, colour and live
// lines: a terminal with colour (so not NO_COLOR, TERM=dumb or an old
// Windows console, see style.For), outside CI, and plain not asked for.
func Dressed(st style.Style, getenv func(string) string, plain bool) bool {
	return !plain && st.IsTerminal() && st.HasColor() && getenv("CI") == ""
}

// New is the Out for w: styled when w is a terminal that is Dressed.
func New(w io.Writer, getenv func(string) string, plain bool) *Out {
	st := style.For(w, getenv)
	if !Dressed(st, getenv, plain) {
		return Plain(w)
	}
	return &Out{w: w, st: st, styled: true}
}

// Plain writes every line exactly as given.
func Plain(w io.Writer) *Out { return &Out{w: w, st: style.Plain} }

// Styled is a terminal's Out, for tests.
func Styled(w io.Writer) *Out { return &Out{w: w, st: style.Terminal(true), styled: true} }

// IsStyled is whether lines get marks and colour.
func (o *Out) IsStyled() bool { return o.styled }

// Style is the style the lines are written in.
func (o *Out) Style() style.Style { return o.st }

// Writer is the stream, for output that is not a result line (a table,
// JSON, a usage text).
func (o *Out) Writer() io.Writer { return o.w }

// Success is a line for something done.
func (o *Out) Success(text string) { o.Line(style.Good, text, text) }

// Warn is a line for something that needs the person.
func (o *Out) Warn(text string) { o.Line(style.Warn, text, text) }

// Fail is a line for something that failed.
func (o *Out) Fail(text string) { o.Line(style.Bad, text, text) }

// Info is a line for a note.
func (o *Out) Info(text string) { o.Line(style.Info, text, text) }

// Line writes a line of level: styled, the mark and styled with its first
// letter in capitals; plain, plain as it is. An empty text writes nothing.
func (o *Out) Line(level style.Level, styled, plain string) {
	switch {
	case o.styled && styled != "":
		fmt.Fprintf(o.w, "%s %s\n", o.st.Check(level), Highlight(o.st, style.Capital(styled)))
	case !o.styled && plain != "":
		fmt.Fprintln(o.w, plain)
	}
}

// Hint is a line that says what to do next, after a result: styled, dim
// and under the line before it; plain, as it is.
func (o *Out) Hint(text string) {
	if !o.styled {
		fmt.Fprintln(o.w, text)
		return
	}
	fmt.Fprintf(o.w, "  %s\n", o.dimHighlight(style.Capital(text)))
}

// Fix is how to put a failure right: Text says what to do, and Command
// is the command that does it (hint.Command), "" for none.
type Fix struct{ Text, Command string }

// Try is a Fix: Try("Restart it with", hint.Command("service", "restart")).
func Try(text, command string) Fix { return Fix{Text: text, Command: command} }

// Plain is the fix as the plain line has it: "Restart it with: COMMAND".
func (f Fix) Plain() string {
	if f.Command == "" {
		return f.Text
	}
	return f.Text + ": " + f.Command
}

// Error is a failure on stderr. Plain, it is one line as it always was:
// prefix ("layerdeck update: "), msg, then the fix after a full stop.
// Styled, the failure mark and msg, then the fix on a dim Try: line.
func (o *Out) Error(prefix, msg string, fix Fix) {
	if !o.styled {
		line := prefix + msg
		if fix.Text != "" {
			line += ". " + fix.Plain()
		}
		fmt.Fprintln(o.w, line)
		return
	}
	o.Line(style.Bad, msg, "")
	o.Try(fix)
}

// ErrorNote is Error with a note in place of a fix: where to look, not
// what to run. Styled, the note follows as a Hint.
func (o *Out) ErrorNote(prefix, msg, note string) {
	if !o.styled {
		o.Error(prefix, msg, Fix{Text: note})
		return
	}
	o.Line(style.Bad, msg, "")
	o.Hint(note)
}

// Try writes a fix on a line of its own: styled, "  Try: restart it with
// COMMAND", dim with the command coloured; plain, the fix as it is.
func (o *Out) Try(fix Fix) {
	if fix.Text == "" {
		return
	}
	if !o.styled {
		fmt.Fprintln(o.w, fix.Plain())
		return
	}
	// "Try again with" reads as it is; any other fix follows "Try: ".
	text := "Try: " + lowerFirst(fix.Text)
	if strings.HasPrefix(fix.Text, "Try ") {
		text = fix.Text
	}
	line := "  " + o.dimHighlight(text)
	if fix.Command != "" {
		line += " " + o.st.Cyan(fix.Command)
	}
	fmt.Fprintln(o.w, line)
}

// Heading is a bold line, a section's or a report's name; plain as it is.
func (o *Out) Heading(text string) {
	fmt.Fprintln(o.w, o.st.Bold(text))
}

// Command is a command to run, coloured when styled.
func (o *Out) Command(cmd string) string { return o.st.Cyan(cmd) }

// dimHighlight is text dim, its commands coloured as Highlight colours
// them.
func (o *Out) dimHighlight(text string) string {
	var b strings.Builder
	for _, p := range parts(text) {
		switch p.kind {
		case partCommand:
			b.WriteString(o.st.Cyan(p.text))
		default:
			b.WriteString(o.st.Dim(p.text))
		}
	}
	return b.String()
}

// Highlight colours what a person may copy out of text in style st: each
// command of this binary (it starts with hint.Program, quoted as a
// command is) in the status screen's command colour, and each absolute
// path in bold. Without colour text is returned as it is.
func Highlight(st style.Style, text string) string {
	if !st.HasColor() {
		return text
	}
	var b strings.Builder
	for _, p := range parts(text) {
		switch p.kind {
		case partCommand:
			b.WriteString(st.Cyan(p.text))
		case partPath:
			b.WriteString(st.Bold(p.text))
		default:
			b.WriteString(p.text)
		}
	}
	return b.String()
}

type partKind int

const (
	partText partKind = iota
	partCommand
	partPath
)

type part struct {
	kind partKind
	text string
}

// program is this binary as a command starts with it.
func program() string {
	argv := []string{hint.Program()}
	if runtime.GOOS == "windows" {
		return hint.JoinWindows(argv)
	}
	return hint.JoinPOSIX(argv)
}

// parts splits text into plain text, commands and paths.
func parts(text string) []part {
	prog := program()
	var out []part
	add := func(k partKind, s string) {
		if s == "" {
			return
		}
		if n := len(out); n > 0 && out[n-1].kind == k {
			out[n-1].text += s
			return
		}
		out = append(out, part{k, s})
	}
	for len(text) > 0 {
		i := strings.Index(text, prog)
		if i < 0 {
			splitPaths(text, add)
			break
		}
		after := text[i+len(prog):]
		if (i > 0 && !boundary(text[i-1])) || (after != "" && after[0] != ' ' && after[0] != '\n' && !closesWord(after)) {
			// prog inside a longer word is not a command: the text up to
			// the end of that word is read as text.
			end, _ := word(text, i)
			end = max(end, i+len(prog))
			splitPaths(text[:end], add)
			text = text[end:]
			continue
		}
		splitPaths(text[:i], add)
		n := commandEnd(text[i:], len(prog))
		add(partCommand, text[i:i+n])
		text = text[i+n:]
	}
	return out
}

// boundary is whether a command may start after c.
func boundary(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '(' || c == '`' }

// commandEnd is the length of the command at the start of s, whose
// program takes the first n bytes: its words run to the end of s, or up
// to a comma, a full stop, a semicolon or a closing bracket that ends a
// word outside quotes, or a word that opens a bracket.
func commandEnd(s string, n int) int {
	i := n
	for i < len(s) {
		if s[i] != ' ' || i+1 >= len(s) {
			break
		}
		j := i + 1
		if s[j] == '(' || s[j] == '\n' {
			break
		}
		end, stop := word(s, j)
		if end == j {
			break
		}
		i = end
		if stop {
			break
		}
	}
	return i
}

// word is the end of the word at s[j:], and whether it ended the command:
// a word quoted with ' or " runs to its closing quote; a word that ends in
// ",", ".", ";", ":" or ")" ends there, that character left out.
func word(s string, j int) (int, bool) {
	i := j
	var quote byte
	for i < len(s) {
		c := s[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"':
			quote = c
		case c == ' ' || c == '\n':
			return i, false
		case strings.IndexByte(closers, c) >= 0 && closesWord(s[i:]):
			return i, true
		}
		i++
	}
	return i, false
}

// closers are the characters that may end a sentence or a clause after a
// word.
const closers = ",.;:)" //tui-text:allow the punctuation a command ends before

// closesWord is whether s starts with closers only, then a space, a new
// line or the end.
func closesWord(s string) bool {
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == ' ' || s[i] == '\n':
			return true
		case strings.IndexByte(closers, s[i]) < 0:
			return false
		}
	}
	return true
}

// splitPaths adds text, an absolute path in it as a path.
func splitPaths(text string, add func(partKind, string)) {
	for len(text) > 0 {
		i := pathStart(text)
		if i < 0 {
			add(partText, text)
			return
		}
		add(partText, text[:i])
		end, _ := word(text, i)
		// A path ends before a closing bracket or punctuation.
		add(partPath, text[i:end])
		text = text[end:]
	}
}

// pathStart is where the first absolute path in text starts, or -1: a word
// that starts with /, ~/ or a drive letter and :\.
func pathStart(text string) int {
	for i := 0; i < len(text); i++ {
		if i > 0 && !boundary(text[i-1]) {
			continue
		}
		rest := text[i:]
		switch {
		case len(rest) > 1 && rest[0] == '/' && rest[1] != ' ' && rest[1] != '/':
			return i
		case strings.HasPrefix(rest, "~/"):
			return i
		case len(rest) > 3 && isLetter(rest[0]) && rest[1] == ':' && rest[2] == '\\':
			return i
		}
	}
	return -1
}

func isLetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// lowerFirst is text with its first letter small, to follow "Try: ".
func lowerFirst(text string) string {
	r, size := utf8.DecodeRuneInString(text)
	if size == 0 {
		return text
	}
	return string(unicode.ToLower(r)) + text[size:]
}
