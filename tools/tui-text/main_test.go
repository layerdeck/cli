package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tree writes files (path to content) under a new folder and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func check(t *testing.T, root string, pkgs ...string) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(root, pkgs, &out, &errOut)
	if code == 2 {
		t.Fatalf("run: %s", errOut.String())
	}
	return code, out.String()
}

func TestEachBannedCharacterInAStringIsFound(t *testing.T) {
	for char, name := range map[string]string{
		"\u00b7": "middle dot U+00B7",
		"\u2013": "en dash U+2013",
		"\u2014": "em dash U+2014",
		"\u2015": "horizontal bar U+2015",
		";":      "semicolon",
	} {
		t.Run(name, func(t *testing.T) {
			root := tree(t, map[string]string{"ui/ui.go": "package ui\n\nconst a = \"fine\"\n\nfunc f() string {\n\treturn \"one " + char + " two\"\n}\n"})
			code, out := check(t, root, "ui")
			if code != 1 || !strings.HasPrefix(out, "ui/ui.go:6:9: "+name+" in displayed text: ") {
				t.Errorf("exit %d, out %q", code, out)
			}
		})
	}
}

func TestRawStringsAndRunesAreRead(t *testing.T) {
	root := tree(t, map[string]string{"ui/ui.go": "package ui\n\nvar usage = `a\nb; c`\n\nvar sep = '\u00b7'\n\nvar esc = \"a\\u2014b\"\n"})
	code, out := check(t, root, "ui")
	if code != 1 || strings.Count(out, "\n") != 3 || !strings.Contains(out, "ui/ui.go:3:13: semicolon") ||
		!strings.Contains(out, "ui/ui.go:6:11: middle dot") || !strings.Contains(out, "ui/ui.go:8:11: em dash") {
		t.Errorf("exit %d, out\n%s", code, out)
	}
}

func TestCommentsGoSyntaxTagsImportsAndLogLinesPass(t *testing.T) {
	src := `// Package ui; with a comment — and a middle dot · here.
package ui

import (
	"fmt"
	"example.com/x;y"
)

/* a block comment; also — fine */

type row struct {
	Name string ` + "`json:\"name\"; x:\"y\"`" + `
}

func f(n int) string {
	for i := 0; i < n; i++ {
		_ = i
	}
	logx.Infof("written to the log only; %d", n)
	logx.Warnf("%v", fmt.Sprintf("nested; %d", n))
	return fmt.Sprintf("%d items", n)
}
`
	root := tree(t, map[string]string{"ui/ui.go": src})
	if code, out := check(t, root, "ui"); code != 0 || out != "" {
		t.Errorf("exit %d, out\n%s", code, out)
	}
}

func TestEscapeSequencesPassButTheirTextDoesNot(t *testing.T) {
	src := "package ui\n\n" +
		"var a = \"\\x1b[38;5;196mred\\x1b[0m\"\n" +
		"var b = \"\\x1b[%s;%sm\u2580\"\n" +
		"var c = \"\\x1b[%d;%dH\"\n" +
		"var d = \"\\x1b]8;;https://example.com\\x1b\\\\link\\x1b]8;;\\x07\"\n" +
		"var e = \"\\x1b[1mbold; not an escape\\x1b[0m\"\n"
	root := tree(t, map[string]string{"ui/ui.go": src})
	code, out := check(t, root, "ui")
	if code != 1 || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "ui/ui.go:7:9: semicolon") {
		t.Errorf("exit %d, out\n%s", code, out)
	}
}

func TestGoldensAreReadWithoutTheirEscapes(t *testing.T) {
	root := tree(t, map[string]string{
		"ui/ui.go":              "package ui\n",
		"ui/testdata/a.txt":     "\x1b[7m tab \x1b[0m\x1b[38;5;2m\u25cf\x1b[m ok\nServer  host \u00b7 linked\n",
		"ui/testdata/b.json":    "{\"a\": 1; \"b\": \"\u2014\"}\n",
		"ui/testdata/sub/c.txt": "fine\nfine; not\n",
	})
	code, out := check(t, root, "ui")
	want := "ui/testdata/a.txt:2:14: middle dot U+00B7 in displayed text: \"Server  host \u00b7 linked\"\n" +
		"ui/testdata/sub/c.txt:2:5: semicolon in displayed text: \"fine; not\"\n"
	if code != 1 || out != want {
		t.Errorf("exit %d, out\n%s\nwant\n%s", code, out, want)
	}
}

func TestTestFilesAndOtherPackagesAreNotRead(t *testing.T) {
	root := tree(t, map[string]string{
		"ui/ui.go":           "package ui\n\nconst ok = \"fine, and clear\"\n",
		"ui/ui_test.go":      "package ui\n\nconst want = \"a; b \u00b7 c \u2014 d\"\n",
		"cli/main.go":        "package main\n\nconst usage = \"layerdeck \u2014 one; two \u00b7 three\"\n",
		"cli/testdata/x.txt": "a; b\n",
	})
	if code, out := check(t, root, "ui"); code != 0 || out != "" {
		t.Errorf("exit %d, out\n%s", code, out)
	}
	if code, _ := check(t, root, "cli"); code != 1 {
		t.Errorf("the other package, when covered, exits %d", code)
	}
}

func TestRegexpsCharacterReferencesAndAllowedLinesPass(t *testing.T) {
	src := "package ui\n\n" +
		"var re = regexp.MustCompile(`^; printing (.+)`)\n" +
		"var x = strings.NewReplacer(\"&\", \"&amp;\", \"<\", \"&#60;\")\n" +
		"var g = \";\" //tui-text:allow G-code's comment mark\n" +
		"var bare = \"a; b\" //tui-text:allow\n"
	root := tree(t, map[string]string{"ui/ui.go": src})
	code, out := check(t, root, "ui")
	// An allow mark with no reason allows nothing.
	if code != 1 || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, "ui/ui.go:6:12: semicolon") {
		t.Errorf("exit %d, out\n%s", code, out)
	}
}

// A package nobody listed is read: the list is of what is left out.
func TestANewPackageIsCoveredByDefault(t *testing.T) {
	root := tree(t, map[string]string{
		"go.mod":                          "module example.com/x\n",
		"cmd/tool/main.go":                "package main\n\nconst usage = \"tool \u2014 a; b\"\n",
		"internal/brandnew/brandnew.go":   "package brandnew\n\nconst msg = \"done; next\"\n",
		"internal/brandnew/deep/deep.go":  "package deep\n\nconst msg = \"a \u00b7 b\"\n",
		"internal/onlytests/x_test.go":    "package onlytests\n\nconst s = \"a; b\"\n",
		"internal/brandnew/testdata/a.go": "package a\n\nconst s = \"a; b\"\n",
		"tools/dev/main.go":               "package main\n\nconst s = \"a; b\"\n",
		".hidden/h.go":                    "package h\n\nconst s = \"a; b\"\n",
	})
	pkgs, err := packages(root)
	if err != nil {
		t.Fatal(err)
	}
	want := "cmd/tool internal/brandnew internal/brandnew/deep"
	if got := strings.Join(pkgs, " "); got != want {
		t.Errorf("packages %q, want %q", got, want)
	}
	code, out := check(t, root, pkgs...)
	if code != 1 || strings.Count(out, "\n") != 4 {
		t.Errorf("exit %d, out\n%s", code, out)
	}
}

// Every excluded folder exists, so a rename does not leave one read.
func TestEachExcludedFolderExists(t *testing.T) {
	for dir, why := range excluded {
		if why == "" {
			t.Errorf("%s is excluded with no reason", dir)
		}
		if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(dir))); err != nil {
			t.Errorf("excluded %s: %v", dir, err)
		}
	}
}

// The repository passes, the commands' text among it: the check task lint
// runs.
func TestTheRepositoryPasses(t *testing.T) {
	root := filepath.Join("..", "..")
	pkgs, err := packages(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"cmd/layerdeck", "cmd/layerdeck-bg", "internal/progress", "internal/service", "internal/update", "internal/screen"} {
		found := false
		for _, p := range pkgs {
			found = found || p == must
		}
		if !found {
			t.Errorf("%s is not read", must)
		}
	}
	if code, out := check(t, root, pkgs...); code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
}
