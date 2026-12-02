// Command privacy-scan fails when the repository holds a private key, a
// Layerdeck token, a home folder other than the examples tests use, the home
// folder of the user running it, or a word from $LEAK_PATTERNS (the
// production host's name, the owner's user name: passed at run time, so they
// are never written into the public repository). It reads every file under
// DIR and, when DIR is a git checkout, the commits HEAD publishes: each
// message, and each author and committer. An identity that is a GitHub
// noreply address under its own login ("name <123+name@users.noreply.github.com>")
// is what GitHub shows on every commit anyway, so it passes even when the
// login matches $LEAK_PATTERNS; any other identity is scanned like a line.
// It prints where, never what.
//
//	LEAK_PATTERNS='word|other' go run ./tools/privacy-scan [DIR]
package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	keyRE   = regexp.MustCompile(`BEGIN [A-Z ]*PRIVATE KEY`)
	tokenRE = regexp.MustCompile(`mat_[A-Za-z0-9]{20,}`)
	// homeRE is where a home folder's name starts: after /home/ (Linux),
	// /Users/ (macOS) or C:\Users\ (Windows), its backslashes doubled when
	// the path sits in JSON or a Go or Python string.
	homeRE = regexp.MustCompile(`/home/|/Users/|[A-Za-z]:\\{1,2}Users\\{1,2}`)
	// noreplyRE is a GitHub noreply address; the group is the login.
	noreplyRE = regexp.MustCompile(`^(?:[0-9]+\+)?([A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?)@users\.noreply\.github\.com$`)
)

// githubIdentity reports whether name and email are a GitHub login and that
// same login's noreply address: public on every commit, so never a leak.
func githubIdentity(name, email string) bool {
	m := noreplyRE.FindStringSubmatch(email)
	return m != nil && strings.EqualFold(m[1], name)
}

// Commit records as gitLog writes them: fields split by NUL, records ended
// by RS.
const (
	fieldSep  = "\x00"
	recordSep = "\x1e"
)

// gitLog returns the commits HEAD publishes, in the form scanCommits reads,
// or "" when root is not a git checkout.
func gitLog(root string) (string, error) {
	if _, err := os.Stat(filepath.Join(root, ".git")); err != nil {
		return "", nil
	}
	cmd := exec.Command("git", "-C", root, "log", "--format=%h%x00%an%x00%ae%x00%cn%x00%ce%x00%B%x1e", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git log: %w", err)
	}
	return string(out), nil
}

// scanCommits returns "commit HASH: what" for each private detail in the
// commits of log: in a message, or in an identity that is not a GitHub
// login's own noreply address.
func scanCommits(log string, leak *regexp.Regexp, home string) []string {
	var out []string
	for _, rec := range strings.Split(log, recordSep) {
		f := strings.SplitN(strings.TrimLeft(rec, "\n"), fieldSep, 6)
		if len(f) < 6 {
			continue
		}
		hash := f[0]
		for _, id := range [][2]string{{"author", f[1] + "\x00" + f[2]}, {"committer", f[3] + "\x00" + f[4]}} {
			name, email, _ := strings.Cut(id[1], "\x00")
			if githubIdentity(name, email) {
				continue
			}
			for _, what := range scan(name+" <"+email+">", leak, home) {
				_, what, _ = strings.Cut(what, ": ")
				out = append(out, fmt.Sprintf("commit %s: %s: %s", hash, id[0], what))
			}
		}
		for _, what := range scan(f[5], leak, home) {
			out = append(out, fmt.Sprintf("commit %s: message line %s", hash, what))
		}
	}
	return out
}

// examples are the synthetic home folder names tests, goldens and docs use
// on purpose (Task 13's goldens and Task 14's hint tests), exactly: a name
// that only starts like one is still found.
var examples = []string{"me", "alice", "Jane Doe"}

// skipped are folders that are never published: git's own, devbox's, the
// build output, and a local Python virtualenv.
var skipped = map[string]bool{".git": true, ".devbox": true, "build": true, ".venv": true, "__pycache__": true}

// nameByte is a byte a user name can hold.
func nameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
}

// otherHome reports whether line names a home folder that is not exactly an
// example. "/home/" alone, or "/home/$USER", names nobody.
func otherHome(line string) bool {
	for _, loc := range homeRE.FindAllStringIndex(line, -1) {
		rest := line[loc[1]:]
		if rest == "" || !nameByte(rest[0]) {
			continue
		}
		example := false
		for _, ex := range examples {
			if strings.HasPrefix(rest, ex) && (len(rest) == len(ex) || !nameByte(rest[len(ex)])) {
				example = true
				break
			}
		}
		if !example {
			return true
		}
	}
	return false
}

// scan returns "LINE: what" for each private detail in text. It splits the
// text it was given whole, so no line is too long to read.
func scan(text string, leak *regexp.Regexp, home string) []string {
	var out []string
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		if keyRE.MatchString(line) {
			out = append(out, fmt.Sprintf("%d: a private key", n))
		}
		if tokenRE.MatchString(line) {
			out = append(out, fmt.Sprintf("%d: a Layerdeck token", n))
		}
		if otherHome(line) {
			out = append(out, fmt.Sprintf("%d: a home folder that is not an example (use /home/me or C:\\Users\\me)", n))
		}
		if home != "" && strings.Contains(line, home) {
			out = append(out, fmt.Sprintf("%d: the home folder of the user running the scan", n))
		}
		if leak != nil && leak.MatchString(line) {
			out = append(out, fmt.Sprintf("%d: a word from $LEAK_PATTERNS", n))
		}
	}
	return out
}

// run scans root. home is the scanning user's home folder; it is ignored
// when it is an example's, as in a test environment.
// commits is the history to scan, as gitLog writes it ("" for none).
func run(root, patterns, home, commits string, stdout, stderr io.Writer) int {
	var leak *regexp.Regexp
	if patterns != "" {
		re, err := regexp.Compile("(?i)" + patterns)
		if err != nil {
			fmt.Fprintf(stderr, "privacy-scan: LEAK_PATTERNS is not a regular expression: %v\n", err)
			return 2
		}
		leak = re
	}
	if home != "" && !otherHome(home) && homeRE.MatchString(home) {
		home = ""
	}
	var found []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && skipped[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, f := range scan(string(raw), leak, home) {
			found = append(found, rel+":"+f)
		}
		return nil
	})
	if err != nil {
		fmt.Fprintf(stderr, "privacy-scan: %v\n", err)
		return 2
	}
	sort.Strings(found)
	found = append(found, scanCommits(commits, leak, home)...)
	if len(found) > 0 {
		for _, f := range found {
			fmt.Fprintln(stderr, f)
		}
		return 1
	}
	fmt.Fprintln(stdout, "ok: no private details found")
	return 0
}

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	commits, err := gitLog(root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "privacy-scan: %v\n", err)
		os.Exit(2)
	}
	os.Exit(run(root, os.Getenv("LEAK_PATTERNS"), home, commits, os.Stdout, os.Stderr))
}
