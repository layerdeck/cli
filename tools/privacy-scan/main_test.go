package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPrivateDetailsAreFound(t *testing.T) {
	dir := tree(t, map[string]string{
		"key.pem":      "-----BEGIN " + "OPENSSH PRIVATE KEY-----\n",
		"token.txt":    "token mat_" + strings.Repeat("a1", 12) + "\n",
		"home.go":      "const p = \"/home/" + "bob/projects/x\"\n",
		"deep/host.md": "deployed on the " + "prod-box-7 host\n",
	})
	var out, errOut bytes.Buffer
	if code := run(dir, "prod-box-[0-9]|someone", "", "", &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	for _, want := range []string{"key.pem:1: a private key", "token.txt:1: a Layerdeck token", "home.go:1: a home folder that is not an example", filepath.Join("deep", "host.md") + ":1: a word from $LEAK_PATTERNS"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
	if strings.Contains(errOut.String(), "a1a1a1") {
		t.Error("the scan printed the secret it found")
	}
}

// Only the exact example names pass: a real user's home folder, on Linux,
// macOS or Windows (as written, or escaped in JSON), is found, and so is one
// that merely starts like an example.
func TestEveryOtherHomeFolderIsFound(t *testing.T) {
	for _, line := range []string{
		"/home/" + "bob/x", "/home/" + "Bob", "/home/" + "mega/x", "/home/" + "alice2", "/home/" + "me.old",
		"/Users/" + "bob/Library", `C:\Users\` + "bob\\x", `"C:\\Users\\` + `bob\\x"`, `D:\Users\` + "Alice",
		"/home/" + "jane", "/home/" + "Jane Dough",
	} {
		dir := tree(t, map[string]string{"a.txt": line + "\n"})
		var out, errOut bytes.Buffer
		if code := run(dir, "", "", "", &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "a.txt:1: a home folder that is not an example") {
			t.Errorf("%q: exit %d, stderr %q", line, code, errOut.String())
		}
	}
}

// The scanning user's own home folder is found wherever it is, even when
// it is not under /home, /Users or C:\Users.
func TestTheScanningUsersHomeIsFound(t *testing.T) {
	home := filepath.Join(string(filepath.Separator)+"srv", "people", "carol")
	dir := tree(t, map[string]string{"notes.md": "built in " + home + "/src\n"})
	var out, errOut bytes.Buffer
	if code := run(dir, "", home, "", &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "notes.md:1: the home folder of the user running the scan") {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if strings.Contains(errOut.String(), "carol") {
		t.Error("the scan printed the home folder it found")
	}
}

// The synthetic home folders the goldens and tests use on purpose.
func TestTheExamplesAndSkippedFoldersPass(t *testing.T) {
	dir := tree(t, map[string]string{
		"hint_test.go":          "\"/home/me\" \"/home/me/layerdeck/layerdeck\" '/home/Jane Doe/layerdeck' /home/alice/x /home/ /home/$USER\n",
		"names_test.go":         `"C:\Users\me\x.gcode" C:\Users\alice 'C:\Users\Jane Doe\layerdeck.exe'` + "\n",
		"golden/redact.json":    `["C:\\Users\\alice\\cfg.json", "/home/alice/.config"]` + "\n",
		"origin.txt":            "/home/me/Benchy.3mf\n",
		"short.txt":             "mat_short\n",
		"build/dist/x.pem":      "-----BEGIN " + "PRIVATE KEY-----\n",
		".git/config":           "/home/" + "bob\n",
		".devbox/gen/flake.nix": "/home/" + "bob\n",
		".venv/bin/activate":    "/home/" + "bob\n",
	})
	var out, errOut bytes.Buffer
	if code := run(dir, "", "/home/me", "", &out, &errOut); code != 0 {
		t.Errorf("exit %d: %s", code, errOut.String())
	}
	if out.String() != "ok: no private details found\n" {
		t.Errorf("stdout %q", out.String())
	}
}

// A line longer than any scanner buffer is still read to its end: the scan
// never stops early and reports clean.
func TestAnOverLongLineIsScannedToItsEnd(t *testing.T) {
	long := strings.Repeat("x", 20<<20)
	dir := tree(t, map[string]string{
		"big.min.js": long + " -----BEGIN " + "PRIVATE KEY-----\n" + "/home/" + "bob\n",
	})
	var out, errOut bytes.Buffer
	if code := run(dir, "", "", "", &out, &errOut); code != 1 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	for _, want := range []string{"big.min.js:1: a private key", "big.min.js:2: a home folder that is not an example"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
}

func TestABadPatternIsAUsageError(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(t.TempDir(), "(", "", "", &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "LEAK_PATTERNS") {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
}

func commit(hash, an, ae, cn, ce, msg string) string {
	return hash + "\x00" + an + "\x00" + ae + "\x00" + cn + "\x00" + ce + "\x00" + msg + "\x1e\n"
}

// A login's own noreply address is public on every commit, so it passes
// even when the login is a word from $LEAK_PATTERNS; the same word in a
// message, in another identity or in a file is still found.
func TestAGitHubLoginsOwnNoreplyIdentityPasses(t *testing.T) {
	const who = "SomeOwner"
	own := who + "@users.noreply.github.com"
	numbered := "4406080+" + who + "@users.noreply.github.com"
	clean := commit("aaa1111", who, numbered, who, own, "Add the hook\n\nBody.\n")
	var out, errOut bytes.Buffer
	if code := run(t.TempDir(), "someowner|prod-box", "", clean, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	for _, c := range []struct{ log, want string }{
		{commit("bbb2222", "Some Owner", numbered, who, own, "x\n"), "commit bbb2222: author: a word from $LEAK_PATTERNS"},
		{commit("ccc3333", who, "someowner@example.com", who, own, "x\n"), "commit ccc3333: author: a word from $LEAK_PATTERNS"},
		{commit("ddd4444", who, numbered, "Other", "4406080+"+who+"@users.noreply.github.com", "x\n"), "commit ddd4444: committer: a word from $LEAK_PATTERNS"},
		{commit("eee5555", who, numbered, who, own, "Tested by someowner\n"), "commit eee5555: message line 1: a word from $LEAK_PATTERNS"},
		{commit("fff6666", who, numbered, who, own, "x\n\nbuilt in /home/"+"bob/src\n"), "commit fff6666: message line 3: a home folder that is not an example"},
	} {
		var out, errOut bytes.Buffer
		if code := run(t.TempDir(), "someowner|prod-box", "", clean+c.log, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), c.want) {
			t.Errorf("exit %d, stderr %q, want %q", code, errOut.String(), c.want)
		}
	}
	dir := tree(t, map[string]string{"README.md": "Made by " + who + "\n"})
	out.Reset()
	errOut.Reset()
	if code := run(dir, "someowner", "", clean, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "README.md:1: a word from $LEAK_PATTERNS") {
		t.Errorf("a name in a file passed: exit %d, stderr %q", code, errOut.String())
	}
}
