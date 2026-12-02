package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAllowedRunnersPassInEveryForm(t *testing.T) {
	src := `# Never self-hosted: see tools/runner-guard.
jobs:
  a:
    runs-on: ubuntu-24.04 # not self-hosted
    steps:
      - run: go run ./tools/runner-guard # self-hosted is refused
  b:
    strategy:
      matrix:
        os: [ubuntu-24.04, macos-15, "windows-2025"]
    runs-on: ${{ matrix.os }}
  c:
    strategy:
      matrix:
        os:
          - ubuntu-24.04
          - 'macos-15'
        include:
          - os: windows-2025
    runs-on: ${{matrix.os}}
  d:
    runs-on:
      - windows-2025
  e:
    "runs-on": "macos-15"
  f:
    runs-on: ubuntu-24.04
    steps:
      - run: |
          jq '{os: "self-hosted", runs-on: 1}' x.json
          printf '%s\n' "${HOME}" '{}'
        env:
          K: ${{ github.ref }}
      - name: folded
        run: >-
          echo {a: 1}
          os: self-hosted
      - run: echo done
  g:
    # a plain scalar may hold an apostrophe, a colon without a space and a hash
    # without a space before it
    name: it's http://x/#y # c: |
    runs-on: ubuntu-24.04
    on: [push, "pull_request"]
    steps:
    - uses: a/b@v1
      with:
        k: "quoted # not a comment"
    - run: | # a comment after the header
        echo '{'
    - run: >+
        text
`
	if got := check(src); len(got) != 0 {
		t.Errorf("refused: %+v", got)
	}
}

func TestOtherRunnersAreRefusedInEveryForm(t *testing.T) {
	cases := map[string]string{
		"scalar":             "jobs:\n  a:\n    runs-on: self-hosted\n",
		"quoted":             "jobs:\n  a:\n    runs-on: \"self-hosted\"\n",
		"inline list":        "jobs:\n  a:\n    runs-on: [self-hosted, rpi]\n",
		"inline list, mixed": "jobs:\n  a:\n    runs-on: [ubuntu-24.04, self-hosted]\n",
		"block list":         "jobs:\n  a:\n    runs-on:\n      - self-hosted\n      - rpi\n",
		"indentless list":    "jobs:\n  a:\n    runs-on:\n    - self-hosted\n    steps: []\n",
		"runner group":       "jobs:\n  a:\n    runs-on:\n      group: production\n",
		"flow mapping":       "jobs:\n  a:\n    runs-on: {group: production}\n",
		"other hosted label": "jobs:\n  a:\n    runs-on: ubuntu-latest\n",
		"other expression":   "jobs:\n  a:\n    runs-on: ${{ inputs.runner }}\n",
		"no value":           "jobs:\n  a:\n    runs-on:\n    steps: []\n",
		"matrix inline":      "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04, self-hosted]\n",
		"matrix block":       "jobs:\n  a:\n    strategy:\n      matrix:\n        os:\n          - ubuntu-24.04\n          - self-hosted\n",
		"matrix include":     "jobs:\n  a:\n    strategy:\n      matrix:\n        include:\n          - os: self-hosted\n",
		"matrix expression":  "jobs:\n  a:\n    strategy:\n      matrix:\n        os: ${{ fromJSON(vars.RUNNERS) }}\n",
		"crlf":               "jobs:\r\n  a:\r\n    runs-on: self-hosted\r\n",

		"flow matrix include":     "jobs:\n  a:\n    strategy:\n      matrix:\n        include:\n          - {os: self-hosted}\n    runs-on: ${{ matrix.os }}\n",
		"flow include list":       "jobs:\n  a:\n    strategy:\n      matrix: {include: [{os: self-hosted}]}\n    runs-on: ${{ matrix.os }}\n",
		"flow matrix os":          "jobs:\n  a:\n    strategy:\n      matrix: {os: [self-hosted]}\n    runs-on: ${{ matrix.os }}\n",
		"flow job":                "jobs:\n  a: {runs-on: self-hosted, steps: []}\n",
		"flow job, quoted key":    "jobs:\n  a: {\"runs-on\": self-hosted}\n",
		"flow mapping next line":  "jobs:\n  a:\n    strategy:\n      matrix:\n        {os: [self-hosted]}\n    runs-on: ${{ matrix.os }}\n",
		"matrix key expression":   "jobs:\n  a:\n    strategy:\n      matrix: ${{ fromJSON(vars.M) }}\n    runs-on: ${{ matrix.os }}\n",
		"matrix anchor":           "jobs:\n  a:\n    strategy:\n      matrix: *m\n    runs-on: ${{ matrix.os }}\n",
		"include expression":      "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include: ${{ fromJSON(vars.M) }}\n    runs-on: ${{ matrix.os }}\n",
		"matrix.os, no matrix":    "jobs:\n  a:\n    runs-on: ${{ matrix.os }}\n",
		"matrix.os, no os values": "jobs:\n  a:\n    strategy:\n      matrix:\n        node: [20]\n    runs-on: ${{ matrix.os }}\n",
		"matrix.os, other job":    "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n    runs-on: ubuntu-24.04\n  b:\n    runs-on: ${{ matrix.os }}\n",
		"multi-line flow job":     "jobs:\n  a: {\n    steps: [], runs-on: self-hosted }\n",
		"multi-line flow include": "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - {\n              node: 20, os: self-hosted }\n    runs-on: ${{ matrix.os }}\n",
		"flow after block scalar": "jobs:\n  a:\n    steps:\n      - run: |\n          echo {}\n      - {runs-on: self-hosted}\n",
		"key after block scalar":  "jobs:\n  a:\n    steps:\n      - run: |\n          echo x\n        runs-on: self-hosted\n",
		"env os, no matrix":       "jobs:\n  a:\n    env:\n      os: ubuntu-24.04\n    runs-on: ${{ matrix.os }}\n",
		"env os, other matrix":    "jobs:\n  a:\n    env:\n      os: ubuntu-24.04\n    strategy:\n      matrix:\n        node: [20]\n    runs-on: ${{ matrix.os }}\n",
		"exclude os only":         "jobs:\n  a:\n    strategy:\n      matrix:\n        node: [20]\n        exclude:\n          - os: ubuntu-24.04\n    runs-on: ${{ matrix.os }}\n",
		// The forms found by a real YAML parser, which the first three rounds
		// of patches missed: the guard is an allow-list, so none of them is read.
		"flow seq pair include":     "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          [os: self-hosted]\n    runs-on: ${{ matrix.os }}\n",
		"flow seq pair nested":      "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - [os: self-hosted]\n    runs-on: ${{ matrix.os }}\n",
		"flow seq pair job":         "jobs:\n  a: [runs-on: self-hosted]\n",
		"apostrophe anchor":         "jobs: &it's # c: |\n  a:\n    runs-on: self-hosted\n",
		"apostrophe key":            "jobs:\n  it's: # c: |\n    runs-on: self-hosted\n",
		"anchored key":              "jobs:\n  a:\n    &k runs-on: self-hosted\n",
		"tagged key":                "jobs:\n  a:\n    !!str runs-on: self-hosted\n",
		"explicit key":              "jobs:\n  a:\n    ? runs-on\n    : self-hosted\n",
		"escaped quoted key":        "jobs:\n  a:\n    \"\\u0072uns-on\": self-hosted\n",
		"anchored os in include":    "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - &x os: self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"explicit key in include":   "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - ? os\n            : self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"list in list":              "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - - os: self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"tab after dash":            "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          -\tos: self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"tab indent":                "jobs:\n  a:\n\truns-on: self-hosted\n",
		"mixed case runs-on":        "jobs:\n  a:\n    Runs-On: self-hosted\n",
		"upper case os":             "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - OS: self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"mixed case, allowed value": "jobs:\n  a:\n    Runs-On: ubuntu-24.04\n",
		"merge key":                 "jobs:\n  a:\n    <<: *x\n",
		"alias value":               "jobs:\n  a:\n    runs-on: *x\n",
		"tagged value":              "jobs:\n  a:\n    runs-on: !!str self-hosted\n",
		"unclosed quote":            "jobs:\n  a:\n    runs-on: \"self-hosted\n",
		"text after quote":          "jobs:\n  a:\n    runs-on: \"ubuntu-24.04\" x\n",
		"bare dash":                 "jobs:\n  a:\n    steps:\n      -\n        runs-on: self-hosted\n",
		"document marker":           "---\njobs:\n  a:\n    runs-on: self-hosted\n",
		"continued value":           "jobs:\n  a:\n    name: x\n      runs-on: self-hosted\n",
		"block header with text":    "jobs:\n  a:\n    run: | x\n    runs-on: self-hosted\n",
		"block header indicator":    "jobs:\n  a:\n    run: |2\n        x\n      runs-on: self-hosted\n",
		"tagged block header":       "jobs:\n  a:\n    run: !!str |\n      x\n    runs-on: self-hosted\n",
		"carriage return":           "jobs:\n  a:\n    run: x\r    runs-on: self-hosted\n",
		"line separator":            "jobs:\n  a:\n    run: x\u2028    runs-on: self-hosted\n",
		"multi-line flow list":      "jobs:\n  a:\n    steps: [a,\n      b]\n    runs-on: self-hosted\n",
		"runs-on list one line":     "jobs:\n  a:\n    runs-on: [ubuntu-24.04]\n",
		"runs-on block scalar":      "jobs:\n  a:\n    runs-on: |\n      self-hosted\n",
		"first line indented":       "  jobs:\n    a:\n      runs-on: self-hosted\n",
		"list at top":               "- jobs:\n    runs-on: self-hosted\n",
		"include expression item":   "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - ${{ fromJSON(needs.x.outputs.m) }}\n    runs-on: ${{ matrix.os }}\n",
		"include plain item":        "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        include:\n          - self-hosted\n    runs-on: ${{ matrix.os }}\n",
		"exclude expression item":   "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        exclude:\n          - ${{ x }}\n    runs-on: ${{ matrix.os }}\n",
		"other matrix key item":     "jobs:\n  a:\n    strategy:\n      matrix:\n        os: [ubuntu-24.04]\n        node:\n          - ${{ x }}\n    runs-on: ${{ matrix.os }}\n",
		"scalar item, steps":        "jobs:\n  a:\n    runs-on: ubuntu-24.04\n    steps:\n      - echo\n",
		"matrix.os before matrix":   "jobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    strategy:\n      matrix:\n        os: [self-hosted]\n",
	}
	for name, src := range cases {
		if got := check(src); len(got) == 0 {
			t.Errorf("%s passed:\n%s", name, src)
		}
	}
}

func TestAFindingNamesItsLine(t *testing.T) {
	got := check("jobs:\n  a:\n    runs-on: ubuntu-24.04\n  b:\n    runs-on:\n      - self-hosted\n")
	if len(got) != 1 || got[0].Line != 6 || !strings.Contains(got[0].Text, "self-hosted") {
		t.Errorf("findings %+v", got)
	}
}

func TestThisRepositorysWorkflowsPass(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(filepath.Join("..", "..", ".github", "workflows"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if out.String() != "ok: every workflow runs on GitHub-hosted runners\n" {
		t.Errorf("stdout %q", out.String())
	}
}

func TestTheCommandFailsOnARefusedWorkflow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.yaml"), []byte("jobs:\n  x:\n    runs-on:\n      - self-hosted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run(dir, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "x.yaml:4: runs-on: self-hosted is not") || out.Len() != 0 {
		t.Errorf("stdout %q, stderr %q", out.String(), errOut.String())
	}
	if code := run(t.TempDir(), &out, &errOut); code != 1 {
		t.Errorf("an empty folder: exit %d", code)
	}
}
