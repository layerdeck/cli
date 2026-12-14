// Command tui-text fails when text a person reads holds a middle dot
// (U+00B7), a long dash or a semicolon. The long dashes are the em dash
// (U+2014) and the horizontal bar (U+2015), and the en dash (U+2013) too,
// which is easily taken for either.
//
//	go run ./tools/tui-text [ROOT]   (default .)
//
// It reads every package under ROOT but those in excluded, so a new
// package is read from its first commit: the commands' help, usage,
// messages and errors, the screens, the service and update messages, and
// anything else that reaches stdout or stderr. Two kinds of input:
//
//   - every string and rune literal in the package's Go files, test files
//     left out. Comments and Go syntax are not literals. An import path, a
//     struct tag, the arguments of a call into logx (lines only the log
//     file gets) and of a call into regexp (a pattern) are skipped. An
//     escape sequence written whole in a literal (\x1b[38;5;1m, or
//     \x1b[%s;%sm with format verbs as its parameters) is not text, nor is
//     an XML character reference (&amp;), so a ; inside one is allowed. A
//     literal on a line that ends with the comment
//     "//tui-text:allow REASON" is skipped: syntax of another language
//     (G-code's comment mark, a Windows security descriptor, a line of Nix
//     to paste) or text another implementation fixes byte for byte;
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
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// excluded are the folders whose text no person who runs layerdeck reads,
// each with why. Every other folder with Go files is read, a new one too.
var excluded = map[string]string{
	"tools":                              "the developers' own programs, not shipped",
	"internal/testenv":                   "the tests' network guard",
	"internal/parity":                    "the tests' bridge to the Python reference",
	"internal/control/controltest":       "a test double",
	"internal/printer/driver/drivertest": "a test double",
	"internal/service/servicetest":       "a test double",
	"internal/progress/progresstest":     "a test's terminal",
}

// skipDirs are folders that hold no package of this module.
var skipDirs = map[string]bool{"testdata": true, "build": true, "vendor": true, "node_modules": true}

// allowMark ends a line whose literals are not text; a reason follows it.
const allowMark = "//tui-text:allow "

// banned names each refused character.
var banned = map[rune]string{
	'\u00b7': "middle dot U+00B7",
	'\u2013': "en dash U+2013",
	'\u2014': "em dash U+2014",
	'\u2015': "horizontal bar U+2015",
	';':      "semicolon",
}

// notText are the packages whose call arguments are not displayed text:
// logx writes only to the log file, regexp takes a pattern.
var notText = map[string]bool{"logx": true, "regexp": true}

// charRef is an XML character reference, such as &amp; or &#39;.
var charRef = regexp.MustCompile(`^&(?:[A-Za-z][A-Za-z0-9]*|#[0-9]+|#[xX][0-9A-Fa-f]+);`)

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
		if m := charRef.FindString(text[i:]); m != "" {
			i += len(m)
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
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		return nil, err
	}
	// A line that ends with allowMark and a reason holds no text.
	allowed := map[int]bool{}
	for _, cg := range file.Comments {
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, allowMark) && strings.TrimSpace(strings.TrimPrefix(c.Text, allowMark)) != "" {
				allowed[fset.Position(c.Pos()).Line] = true
			}
		}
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
				if id, ok := sel.X.(*ast.Ident); ok && notText[id.Name] {
					return false
				}
			}
		case *ast.BasicLit:
			if !tags[n] && !allowed[fset.Position(n.Pos()).Line] {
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

// packages are the folders under root to read: each one with a Go file
// that is not a test, but the excluded ones and what is under them.
func packages(root string) ([]string, error) {
	var pkgs []string
	seen := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := rel(root, path)
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || skipDirs[d.Name()]) {
				return filepath.SkipDir
			}
			if _, ok := excluded[name]; ok {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			dir := filepath.ToSlash(filepath.Dir(name))
			if !seen[dir] {
				seen[dir] = true
				pkgs = append(pkgs, dir)
			}
		}
		return nil
	})
	return pkgs, err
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
		fmt.Fprintf(stderr, "tui-text: %d banned characters in displayed text: use a comma, a colon or a full stop\n", len(found))
		return 1
	}
	return 0
}

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	pkgs, err := packages(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "tui-text: %v\n", err)
		os.Exit(2)
	}
	os.Exit(run(root, pkgs, os.Stdout, os.Stderr))
}
