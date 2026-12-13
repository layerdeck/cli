package hint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A command spelled into a message by hand instead of through Command:
// "run `layerdeck link`", "run: layerdeck ...", a Python file's option, or
// a python3 command.
var handSpelledRE = regexp.MustCompile("\\b[Rr]un:? `?(python3 )?layerdeck\\b" +
	"|`layerdeck (print|link|listen|outbox|ams|service|update|verify|install|init|run|status|printers|config|doctor)\\b" +
	"|layerdeck_(print|ams)\\.py --|python3 [^ ]*layerdeck")

// handSpelled lists the string literals of one Go file that spell a
// command by hand. A const or var named usage is the help text and may.
func handSpelled(src []byte, name string) []string {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return []string{err.Error()}
	}
	skip := map[*ast.BasicLit]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if spec, ok := n.(*ast.ValueSpec); ok {
			for i, id := range spec.Names {
				if strings.EqualFold(id.Name, "usage") && i < len(spec.Values) {
					ast.Inspect(spec.Values[i], func(m ast.Node) bool {
						if lit, ok := m.(*ast.BasicLit); ok {
							skip[lit] = true
						}
						return true
					})
				}
			}
		}
		return true
	})
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING || skip[lit] {
			return true
		}
		if text, err := strconv.Unquote(lit.Value); err == nil && handSpelledRE.MatchString(text) {
			found = append(found, fset.Position(lit.Pos()).String()+": "+text)
		}
		return true
	})
	return found
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
}

func TestNoMessageSpellsACommandByHand(t *testing.T) {
	root := moduleRoot(t)
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "testdata" || d.Name() == "build" || d.Name() == ".devbox") {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, f := range handSpelled(src, path) {
			t.Errorf("%s; build the command with hint.Command instead", f)
		}
		return nil
	})
}

// What the old phase 1 plan would have shipped (its listen and hook
// messages), and what Python 1.6.5 shipped.
func TestTheGuardCatchesTheOldMessages(t *testing.T) {
	for _, src := range []string{
		"package x\nvar e = \"not linked; run `layerdeck link`\"\n",
		"package x\nfunc f() { println(\"the server rejected the token; run `layerdeck link` to relink\") }\n",
		"package x\nconst m = \"run `layerdeck_print.py --link` to relink\"\n",
		"package x\nvar m = \"not in this build yet; run python3 layerdeck.pyz ams\"\n",
		"package x\nvar m = \"see `layerdeck printers --json`\"\n",
	} {
		if len(handSpelled([]byte(src), "x.go")) != 1 {
			t.Errorf("not caught: %q", src)
		}
	}
	if found := handSpelled([]byte("package x\nconst usage = \"run layerdeck link\"\n"), "x.go"); len(found) != 0 {
		t.Errorf("the usage text was flagged: %v", found)
	}
}
