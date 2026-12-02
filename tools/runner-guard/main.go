// Command runner-guard fails when a workflow could run on a runner that is
// not GitHub-hosted. This repository is public: code from a pull request
// must never reach the self-hosted runner on the production host.
//
//	go run ./tools/runner-guard [DIR]   (default .github/workflows)
//
// The standard library has no YAML reader, and this repository takes no
// dependency for one check, so the guard is an allow-list: a workflow must be
// written in a small subset of YAML that the guard reads in full, and any
// line outside it is refused, with a message naming the line. The subset:
//
//   - block mappings and block sequences, indented with spaces; no tab, no
//     document marker, no second "- " on a line, no bare "-";
//   - a key is [A-Za-z0-9_-]+, bare or in quotes without a backslash; runs-on,
//     os, matrix, include, strategy and jobs must be written in lower case;
//     no "? " key, anchor (&), alias (*), tag (!) or "<<" merge;
//   - a value is a bare scalar, a quoted scalar that closes on its line, a
//     block scalar header (| or > with an optional - or +) whose body (the
//     deeper lines) is text and is not read, or a [flow, list] on one line
//     of plain words; never a { flow mapping }, a "[" or "{" outside a
//     ${{ expression }}, a multi-line scalar, or a value after "key: x: y";
//   - a list item is a mapping entry ("- key: value"), except under runs-on
//     and os, which take scalar items: a scalar item anywhere else (under
//     include, say) could be an expression that expands to a mapping;
//   - a # starts a comment only at the start of a line or after a space,
//     outside a quoted scalar.
//
// Within that subset it accepts only the runners in allowed, for every
// runs-on value (a scalar or a block list) and every os value (a scalar, a
// block list or a flow list). runs-on: ${{ matrix.os }} is accepted only in a
// job with an os value under its own strategy.matrix (the os list, or os in
// an include entry): an os key anywhere else is checked, but does not count.
// matrix and include must be blocks. A runner group is refused.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var allowed = map[string]bool{"ubuntu-24.04": true, "macos-15": true, "windows-2025": true}

var (
	matrixOS = regexp.MustCompile(`^\$\{\{\s*matrix\.os\s*\}\}$`)
	// exprRE is a ${{ expression }}, whose braces are not a flow mapping.
	exprRE   = regexp.MustCompile(`\$\{\{.*?\}\}`)
	keyRE    = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	blockRE  = regexp.MustCompile(`^[|>][-+]?$`)
	itemRE   = regexp.MustCompile(`^[A-Za-z0-9_./+@-]+$`)
	watching = map[string]bool{"runs-on": true, "os": true, "matrix": true, "include": true, "strategy": true, "jobs": true}
)

type finding struct {
	Line int
	Text string
}

type valueKind int

const (
	vEmpty valueKind = iota
	vScalar
	vBlock
	vList
)

// value is what follows a key's colon, or a list item's dash.
type value struct {
	kind  valueKind
	text  string   // vScalar, unquoted
	items []string // vList
}

// scanQuoted reads a quoted scalar at the start of s and returns its text and
// what follows the closing quote. A backslash is refused: the guard does not
// read escapes, and "runs-on" would otherwise name a key it cannot see.
func scanQuoted(s string) (inner, after, problem string) {
	q := s[0]
	end := strings.IndexByte(s[1:], q)
	if end < 0 {
		return "", "", "a quote that does not close on its line"
	}
	inner, after = s[1:1+end], s[2+end:]
	if strings.Contains(inner, `\`) {
		return "", "", "a backslash in a quoted scalar"
	}
	return inner, after, ""
}

// commentOrEmpty reports whether s is nothing, or spaces and a # comment.
func commentOrEmpty(s string) bool {
	t := strings.TrimLeft(s, " ")
	return t == "" || (s[0] == ' ' && t[0] == '#')
}

// cutComment drops a # comment from a bare scalar: a # at the start, or after
// a space.
func cutComment(s string) string {
	for i := range s {
		if s[i] == '#' && (i == 0 || s[i-1] == ' ') {
			return strings.TrimRight(s[:i], " ")
		}
	}
	return strings.TrimRight(s, " ")
}

// parseValue reads the text after a colon or a dash.
func parseValue(v string) (value, string) {
	v = strings.TrimLeft(v, " ")
	if v == "" || v[0] == '#' {
		return value{kind: vEmpty}, ""
	}
	switch v[0] {
	case '"', '\'':
		inner, after, problem := scanQuoted(v)
		if problem != "" {
			return value{}, problem
		}
		if !commentOrEmpty(after) {
			return value{}, "text after a quoted scalar"
		}
		return value{kind: vScalar, text: inner}, ""
	case '|', '>':
		head, tail, _ := strings.Cut(v, " ")
		if !blockRE.MatchString(head) || !commentOrEmpty(" "+tail) {
			return value{}, "a block scalar header this guard does not read: " + v
		}
		return value{kind: vBlock}, ""
	case '[':
		text := cutComment(v)
		if !strings.HasSuffix(text, "]") {
			return value{}, "a list that does not close on its line"
		}
		inner := strings.TrimSpace(text[1 : len(text)-1])
		var items []string
		if inner != "" {
			for _, item := range strings.Split(inner, ",") {
				item = strings.TrimSpace(item)
				if len(item) >= 2 && (item[0] == '"' || item[0] == '\'') && item[len(item)-1] == item[0] {
					item = item[1 : len(item)-1]
				}
				if !itemRE.MatchString(item) {
					return value{}, "a list item this guard does not read: " + item
				}
				items = append(items, item)
			}
		}
		return value{kind: vList, items: items}, ""
	case '{', '}', ']', '&', '*', '!', '%', '@', '`', ',':
		return value{}, "a value starting with " + string(v[0]) + " (a flow mapping, anchor, alias or tag) is not one this guard reads"
	case '?', ':', '-':
		if len(v) == 1 || v[1] == ' ' {
			return value{}, "a value starting with " + string(v[0]) + " is not one this guard reads"
		}
	}
	text := cutComment(v)
	flat := exprRE.ReplaceAllString(text, "X")
	switch {
	case strings.ContainsAny(flat, "{["):
		return value{}, "a { or [ outside a ${{ expression }} is not one this guard reads: " + text
	case strings.Contains(flat, ": ") || strings.HasSuffix(flat, ":"):
		return value{}, "a value with a colon is not one this guard reads: " + text
	}
	return value{kind: vScalar, text: text}, ""
}

// entry is one structural line: a key (with or without a "- " before it) or a
// list item that is a scalar.
type entry struct {
	indent int // of the line, or of its "- "
	k      int // of the key, past a "- "
	dash   bool
	hasKey bool
	key    string
	val    value
}

// colonPos is the first colon that ends a key: one followed by a space, or
// the last character.
func colonPos(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ') {
			return i
		}
	}
	return -1
}

func parseLine(trimmed string, indent int) (entry, string) {
	e := entry{indent: indent, k: indent}
	rest := trimmed
	if rest == "-" {
		return e, "a bare - (write the first key after the dash)"
	}
	if strings.HasPrefix(rest, "- ") {
		e.dash = true
		rest = strings.TrimLeft(rest[2:], " ")
		e.k = indent + len(trimmed) - len(rest)
		if rest == "" || strings.HasPrefix(rest, "- ") || rest == "-" {
			return e, "a list inside a list or an empty item"
		}
	}
	var after string
	switch rest[0] {
	case '"', '\'':
		inner, tail, problem := scanQuoted(rest)
		if problem != "" {
			return e, problem
		}
		t := strings.TrimLeft(tail, " ")
		if strings.HasPrefix(t, ":") && (len(t) == 1 || t[1] == ' ') {
			e.hasKey, e.key, after = true, inner, t[1:]
		}
	default:
		if pos := colonPos(rest); pos >= 0 {
			e.hasKey, e.key, after = true, strings.TrimRight(rest[:pos], " "), rest[pos+1:]
		}
	}
	if !e.hasKey {
		if !e.dash {
			return e, "a line that is neither a key nor a list item"
		}
		after = rest
	} else {
		if !keyRE.MatchString(e.key) {
			return e, "a key this guard does not read: " + e.key
		}
		if lower := strings.ToLower(e.key); watching[lower] && lower != e.key {
			return e, "the key " + e.key + " must be written in lower case"
		}
	}
	var problem string
	e.val, problem = parseValue(after)
	if problem == "" && !e.hasKey && e.val.kind == vEmpty {
		problem = "an empty list item"
	}
	return e, problem
}

// oddBreak reports a character YAML may read as a line break or that has no
// place in a workflow: the guard splits lines on \n alone.
func oddBreak(line string) bool {
	for _, r := range line {
		if r < 0x20 && r != '\t' || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 || r == 0xFEFF {
			return true
		}
	}
	return false
}

type level struct {
	indent int
	seq    bool
}

type pathKey struct {
	key    string
	indent int
	line   int
}

// check returns every refused line in src: a form outside the subset, or a
// runs-on or os value that is not an allowed GitHub-hosted runner.
func check(src string) []finding {
	var out []finding
	bad := func(line int, format string, a ...any) {
		out = append(out, finding{Line: line, Text: fmt.Sprintf(format, a...)})
	}

	// path is the chain of mapping keys around the current line. An os value
	// counts toward matrix.os only under jobs.<job>.strategy.matrix.os or
	// ...matrix.include.os.
	var path []pathKey
	inMatrix := func() bool {
		k := func(i int) string { return path[i].key }
		n := len(path)
		return n >= 5 && k(0) == "jobs" && k(2) == "strategy" && k(3) == "matrix" && k(n-1) == "os" &&
			(n == 5 || n == 6 && k(4) == "include")
	}
	// A job that says runs-on: ${{ matrix.os }} is safe only when its matrix
	// os values were read (and so checked): job tracks that per job.
	var job struct {
		osValues int
		refs     []int
	}
	flushJob := func() {
		if job.osValues == 0 {
			for _, line := range job.refs {
				bad(line, "runs-on: ${{ matrix.os }} in a job with no os value under its strategy.matrix")
			}
		}
		job.osValues, job.refs = 0, nil
	}
	runner := func(key string, line int, text string) {
		if key == "os" && inMatrix() {
			job.osValues++
		}
		switch {
		case key == "runs-on" && matrixOS.MatchString(text):
			job.refs = append(job.refs, line)
		case !allowed[text]:
			bad(line, "%s: %s is not a GitHub-hosted runner this repository allows", key, text)
		}
	}
	// pending is a runs-on: or os: with nothing after the colon: its value is
	// the list below it, which needs an item.
	var pending *struct {
		key   string
		line  int
		items int
	}
	closePending := func() {
		if pending != nil && pending.items == 0 {
			bad(pending.line, "%s: no value this guard can read", pending.key)
		}
		pending = nil
	}

	var levels []level
	prevK, prevOpens := 0, false
	blockThreshold := -1 // the indent a block scalar's body must exceed; -1 outside one

	for i, raw := range strings.Split(src, "\n") {
		n := i + 1
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimLeft(line, " ")
		indent := len(line) - len(trimmed)
		if oddBreak(line) {
			bad(n, "a control character or line break this guard does not read")
			continue
		}
		if blockThreshold >= 0 {
			if strings.TrimSpace(line) == "" || indent > blockThreshold {
				continue
			}
			blockThreshold = -1
		}
		if strings.Contains(line, "\t") {
			bad(n, "a tab: indent with spaces")
			continue
		}
		if trimmed == "" || trimmed[0] == '#' {
			continue
		}
		trimmed = strings.TrimRight(trimmed, " ")

		e, problem := parseLine(trimmed, indent)
		if problem != "" {
			bad(n, "%s", problem)
			continue
		}

		// Indentation: every line sits at an open level, or opens one under a
		// key with no value.
		if !e.dash {
			for len(levels) > 0 && (levels[len(levels)-1].indent > indent || levels[len(levels)-1].indent == indent && levels[len(levels)-1].seq) {
				levels = levels[:len(levels)-1]
			}
		} else {
			for len(levels) > 0 && levels[len(levels)-1].indent > indent {
				levels = levels[:len(levels)-1]
			}
		}
		switch top := len(levels) - 1; {
		case top < 0:
			if indent != 0 || e.dash {
				bad(n, "the document must start with a mapping at column 0")
				continue
			}
			levels = append(levels, level{indent, false})
		case levels[top].indent == indent && levels[top].seq == e.dash:
		case e.dash && levels[top].indent == indent && prevOpens && prevK == indent:
			levels = append(levels, level{indent, true})
		case levels[top].indent < indent && prevOpens && indent > prevK:
			levels = append(levels, level{indent, e.dash})
		default:
			bad(n, "indentation this guard does not read (a continued value, or a dedent to no level)")
			continue
		}
		if e.dash && e.hasKey {
			levels = append(levels, level{e.k, false})
		}
		prevK, prevOpens = e.indent, false
		if e.hasKey {
			prevK = e.k
		}

		switch e.val.kind {
		case vBlock:
			blockThreshold = e.indent
			if e.hasKey {
				blockThreshold = e.k
			}
		case vEmpty:
			prevOpens = e.hasKey
		}

		if !e.hasKey {
			// A scalar list item: it belongs to the key above it.
			for len(path) > 0 && path[len(path)-1].indent > e.indent {
				path = path[:len(path)-1]
			}
			var owner *pathKey
			if len(path) > 0 {
				owner = &path[len(path)-1]
			}
			if pending != nil && owner != nil && owner.line == pending.line {
				pending.items++
			} else {
				closePending()
			}
			switch {
			case owner != nil && (owner.key == "runs-on" || owner.key == "os"):
				if e.val.kind != vScalar {
					bad(n, "%s: a list item this guard does not read", owner.key)
				} else {
					runner(owner.key, n, e.val.text)
				}
			default:
				// Only runs-on and os take scalar items. Anywhere else one
				// could be an expression that expands to a mapping (under
				// include: ${{ fromJSON(...) }}), so write mapping entries.
				bad(n, "a list item that is not a mapping entry is not one this guard reads: only runs-on and os take scalar items")
			}
			continue
		}

		for len(path) > 0 && path[len(path)-1].indent >= e.k {
			path = path[:len(path)-1]
		}
		if pending != nil && len(path) > 0 && path[len(path)-1].line == pending.line {
			// A mapping under runs-on or os: refused below, once.
			pending.items++
		}
		closePending()
		if len(path) > 0 && (path[len(path)-1].key == "runs-on" || path[len(path)-1].key == "os") {
			bad(n, "%s: a mapping (a runner group or labels) is not a GitHub-hosted runner", path[len(path)-1].key)
		}
		if len(path)+1 <= 2 {
			flushJob()
		}
		path = append(path, pathKey{e.key, e.k, n})

		switch e.key {
		case "matrix", "include":
			if e.val.kind != vEmpty {
				bad(n, "%s: only a block is read: the os values sit on the lines below", e.key)
			}
		case "runs-on", "os":
			switch e.val.kind {
			case vEmpty:
				pending = &struct {
					key   string
					line  int
					items int
				}{e.key, n, 0}
			case vScalar:
				runner(e.key, n, e.val.text)
			case vList:
				switch {
				case e.key == "runs-on":
					bad(n, "runs-on: a list on one line is not one this guard reads: write a block list")
				case len(e.val.items) == 0:
					bad(n, "os: an empty list")
				default:
					for _, item := range e.val.items {
						runner(e.key, n, item)
					}
				}
			default:
				bad(n, "%s: a block scalar is not a GitHub-hosted runner", e.key)
			}
		}
	}
	closePending()
	flushJob()
	sort.SliceStable(out, func(i, j int) bool { return out[i].Line < out[j].Line })
	return out
}

func run(dir string, stdout, stderr io.Writer) int {
	var files []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		found, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil {
			fmt.Fprintf(stderr, "runner-guard: %v\n", err)
			return 1
		}
		files = append(files, found...)
	}
	sort.Strings(files)
	if len(files) == 0 {
		fmt.Fprintf(stderr, "runner-guard: no workflows in %s\n", dir)
		return 1
	}
	refused := 0
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(stderr, "runner-guard: %v\n", err)
			return 1
		}
		for _, f := range check(string(raw)) {
			refused++
			fmt.Fprintf(stderr, "%s:%d: %s\n", file, f.Line, f.Text)
		}
	}
	if refused > 0 {
		fmt.Fprintln(stderr, "use ubuntu-24.04, macos-15 or windows-2025, in the YAML subset described in tools/runner-guard: this public repository must never run on a self-hosted runner")
		return 1
	}
	fmt.Fprintln(stdout, "ok: every workflow runs on GitHub-hosted runners")
	return 0
}

func main() {
	dir := filepath.Join(".github", "workflows")
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	os.Exit(run(dir, os.Stdout, os.Stderr))
}
