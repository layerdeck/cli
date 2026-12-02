package testenv

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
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

func skipDir(name string) bool {
	return name == ".git" || name == ".devbox" || name == "testdata" || name == "dist" || name == "build" || name == "node_modules"
}

// Every package with tests starts them in a temporary home with the
// loopback-only dialer (testguard.py's guard, test__guard.py's check).
func TestEveryPackageWithTestsIsolatesThem(t *testing.T) {
	root := moduleRoot(t)
	withTests := map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && skipDir(d.Name()) {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(path, "_test.go") {
			withTests[filepath.Dir(path)] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for dir := range withTests {
		raw, err := os.ReadFile(filepath.Join(dir, "testmain_test.go"))
		if err != nil || !strings.Contains(string(raw), "Main(m)") {
			rel, _ := filepath.Rel(root, dir)
			t.Errorf("%s has tests but no testmain_test.go calling testenv.Main(m)", rel)
		}
	}
}

// Only netx dials. Everything else takes a netx.DialFunc, so tests can
// hand it the loopback-only one.
var forbidden = map[string]map[string]bool{
	"net":  {"Dial": true, "DialTimeout": true, "Dialer": true, "DialTCP": true, "DialUDP": true, "DialUnix": true},
	"http": {"DefaultClient": true, "DefaultTransport": true, "Get": true, "Post": true, "Head": true, "PostForm": true},
	"tls":  {"Dial": true, "DialWithDialer": true, "Dialer": true},
}

// forbiddenUses lists every way file reaches the network around netx: a
// forbidden name; an http.Client without its own Transport (it would use
// http.DefaultTransport), whether written as a literal, with new or as a
// zero var; and an http.Transport that does not dial through DialContext.
func forbiddenUses(fset *token.FileSet, file *ast.File) []string {
	var out []string
	is := func(e ast.Expr, pkg, name string) bool {
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && id.Name == pkg && sel.Sel.Name == name
	}
	has := func(lit *ast.CompositeLit, field string) bool {
		for _, el := range lit.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				if id, ok := kv.Key.(*ast.Ident); ok && id.Name == field {
					return true
				}
			}
		}
		return false
	}
	say := func(n ast.Node, what string) {
		out = append(out, fmt.Sprintf("%s: %s", fset.Position(n.Pos()), what))
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := n.X.(*ast.Ident); ok && forbidden[pkg.Name][n.Sel.Name] {
				say(n, pkg.Name+"."+n.Sel.Name)
			}
		case *ast.CompositeLit:
			switch {
			case is(n.Type, "http", "Client") && !has(n, "Transport"):
				say(n, "an http.Client without its own Transport")
			case is(n.Type, "http", "Transport") && (!has(n, "DialContext") || has(n, "Dial") || has(n, "DialTLS") || has(n, "DialTLSContext")):
				say(n, "an http.Transport that does not dial through DialContext")
			}
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 && (is(n.Args[0], "http", "Client") || is(n.Args[0], "http", "Transport")) {
				say(n, "new(http.Client) or new(http.Transport)")
			}
		case *ast.ValueSpec:
			if (is(n.Type, "http", "Client") || is(n.Type, "http", "Transport")) && len(n.Values) == 0 {
				say(n, "a zero http.Client or http.Transport")
			}
		}
		return true
	})
	return out
}

func TestTheDialGuardSeesEveryWayAround(t *testing.T) {
	src := `package p

import (
	"crypto/tls"
	"net/http"
)

func refused() {
	_ = &http.Client{}
	_ = http.Client{Timeout: 1}
	_ = new(http.Client)
	var c http.Client
	_ = c
	_ = &http.Transport{}
	_, _ = tls.Dial("tcp", "x:1", nil)
	_, _ = tls.DialWithDialer(nil, "tcp", "x:1", nil)
	_ = http.Get
}

func allowed() {
	_ = &http.Client{Transport: &http.Transport{DialContext: nil}}
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := forbiddenUses(fset, file); len(got) != 8 {
		t.Errorf("found %d, want 8:\n%s", len(got), strings.Join(got, "\n"))
	}
}

func TestOnlyNetxDials(t *testing.T) {
	root := moduleRoot(t)
	allowed := map[string]bool{filepath.Join(root, "internal", "netx"): true, filepath.Join(root, "internal", "testenv"): true}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (skipDir(d.Name()) || allowed[path]) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, use := range forbiddenUses(fset, file) {
			t.Errorf("%s; take a netx.DialFunc instead", use)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
