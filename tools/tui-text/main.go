// Command tui-text fails when text the terminal UI shows holds a middle dot
// (U+00B7), a long dash or a semicolon. The long dashes are the em dash
// (U+2014) and the horizontal bar (U+2015), and the en dash (U+2013) too,
// which is easily taken for either.
//
//	go run ./tools/tui-text [ROOT]   (default .)
//
// It reads the packages in covered: the status screen and the setup screen,
// and the packages whose words they show (the status lines, the update
// lines that status, doctor and update --check print as well, the problems
// and their hints, the outbox the Outbox tab acts on, the account line and
// the symbols). Two kinds of input:
//
//   - every string and rune literal in the package's Go files, test files
//     left out. Comments and Go syntax are not literals. An import path, a
//     struct tag and the arguments of a call into logx (lines only the log
//     file gets) are skipped. An escape sequence written whole in a literal
//     (\x1b[38;5;1m, or \x1b[%s;%sm with format verbs as its parameters)
//     is not text, so a ; inside one is allowed;
//   - every *.txt under the package's testdata: the screens' goldens,
//     which hold the text built at run time. Escape sequences are skipped
//     there too.
//
// Each finding is printed as file:line:column, the character and the text.
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// covered are the packages whose text a terminal screen shows.
var covered = []string{
	"internal/screen",
	"internal/setup",
	"internal/tui",
	"internal/status",
	"internal/update",
	"internal/doctor",
	"internal/problem",
	"internal/hint",
	"internal/me",
	"internal/style",
	"internal/outbox",
	"internal/progress",
}

// banned names each refused character.
var banned = map[rune]string{
	'\u00b7': "middle dot U+00B7",
	'\u2013': "en dash U+2013",
	'\u2014': "em dash U+2014",
	'\u2015': "horizontal bar U+2015",
	';':      "semicolon",
}

// logOnly are the packages whose calls write only to the log file.
var logOnly = map[string]bool{"logx": true}

type finding struct {
	Pos  string
	Char rune
	Text string
}

func (f finding) String() string {
	return fmt.Sprintf("%s: %s in displayed text: %q", f.Pos, banned[f.Char], f.Text)
}

// skipEscape returns the length of the escape sequence at the start of s
// (a CSI such as \x1b[1;31m, or an OSC ended by BEL or ST), or 0.
func skipEscape(s string) int {
	if len(s) < 2 || s[0] != 0x1b {
		return 0
	}
	switch s[1] {
	case '[':
		for i := 2; i < len(s); i++ {
			c := s[i]
			if c == '%' {
				// A format verb fills in a parameter: "\x1b[%d;%dm".
				if n := verbLen(s[i:]); n > 0 {
					i += n - 1
					continue
				}
			}
			if c >= 0x40 && c <= 0x7e {
				return i + 1 // the final byte
			}
			if c < 0x20 || c > 0x7e {
				return i // not a sequence after all: stop before it
			}
		}
		return len(s)
	case ']':
		for i := 2; i < len(s); i++ {
			if s[i] == 0x07 {
				return i + 1
			}
			if s[i] == 0x1b && i+1 < len(s) && s[i+1] == '\\' {
				return i + 2
			}
		}
		return len(s)
	}
	return 2
}

// verbLen returns the length of the fmt verb at the start of s ("%d",
// "%-3s", "%[2]d"), or 0.
func verbLen(s string) int {
	if len(s) < 2 || s[0] != '%' {
		return 0
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case strings.IndexByte("+-# 0123456789.*[]", c) >= 0:
		case c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z':
			return i + 1
		default:
			return 0
		}
	}
	return 0
}

// bannedIn returns each refused character in text, in order, escape
// sequences left out.
func bannedIn(text string) []rune {
	var out []rune
	for i := 0; i < len(text); {
		if n := skipEscape(text[i:]); n > 0 {
			i += n
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if _, bad := banned[r]; bad {
			out = append(out, r)
		}
		i += size
	}
	return out
}

// scanGo reads one Go file's literals.
func scanGo(fset *token.FileSet, name string, src []byte) ([]finding, error) {
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	// A struct tag is metadata, not text.
	tags := map[*ast.BasicLit]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if f, ok := n.(*ast.Field); ok && f.Tag != nil {
			tags[f.Tag] = true
		}
		return true
	})
	var out []finding
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.ImportSpec:
			return false
		case *ast.CallExpr:
			if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
				if id, ok := sel.X.(*ast.Ident); ok && logOnly[id.Name] {
					return false
				}
			}
		case *ast.BasicLit:
			if !tags[n] {
				out = append(out, literal(fset, n)...)
			}
		}
		return true
	})
	return out, nil
}

func literal(fset *token.FileSet, lit *ast.BasicLit) []finding {
	if lit.Kind != token.STRING && lit.Kind != token.CHAR {
		return nil
	}
	text, err := strconv.Unquote(lit.Value)
	if err != nil {
		return nil
	}
	var out []finding
	for _, r := range bannedIn(text) {
		out = append(out, finding{fset.Position(lit.Pos()).String(), r, text})
	}
	return out
}

// scanText reads a golden, line by line.
func scanText(name string, src []byte) []finding {
	var out []finding
	for i, line := range strings.Split(string(src), "\n") {
		for _, r := range bannedIn(line) {
			col := strings.IndexRune(line, r) + 1
			out = append(out, finding{fmt.Sprintf("%s:%d:%d", name, i+1, col), r, line})
		}
	}
	return out
}

// scan reads the packages in pkgs under root.
func scan(root string, pkgs []string) ([]finding, error) {
	fset := token.NewFileSet()
	var out []finding
	for _, pkg := range pkgs {
		dir := filepath.Join(root, filepath.FromSlash(pkg))
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			src, err := os.ReadFile(path)
			if err != nil {
				return nil, err
			}
			found, err := scanGo(fset, rel(root, path), src)
			if err != nil {
				return nil, err
			}
			out = append(out, found...)
		}
		testdata := filepath.Join(dir, "testdata")
		if _, err := os.Stat(testdata); err != nil {
			continue
		}
		err = filepath.WalkDir(testdata, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Ext(path) != ".txt" {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out = append(out, scanText(rel(root, path), src)...)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func rel(root, path string) string {
	if r, err := filepath.Rel(root, path); err == nil {
		return filepath.ToSlash(r)
	}
	return path
}

func run(root string, pkgs []string, stdout, stderr io.Writer) int {
	found, err := scan(root, pkgs)
	if err != nil {
		fmt.Fprintf(stderr, "tui-text: %v\n", err)
		return 2
	}
	for _, f := range found {
		fmt.Fprintln(stdout, f)
	}
	if len(found) > 0 {
		fmt.Fprintf(stderr, "tui-text: %d banned characters in terminal text: use a comma, a colon or a full stop\n", len(found))
		return 1
	}
	return 0
}

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	os.Exit(run(root, covered, os.Stdout, os.Stderr))
}
