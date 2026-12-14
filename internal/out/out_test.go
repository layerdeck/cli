package out

import (
	"bytes"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/style"
)

// useProgram sets the binary the commands in a test name.
func useProgram(t *testing.T) { t.Cleanup(hint.SetProgram("/opt/ld/layerdeck")) }

const (
	esc   = "\x1b"
	cyan  = "\x1b[36m"
	reset = "\x1b[0m"
)

// Each helper, in a terminal and plain: plain is the text exactly, with
// no escape sequence and no carriage return; a terminal gets the mark.
func TestEachLineStyledAndPlain(t *testing.T) {
	useProgram(t)
	restart := hint.Command("service", "restart")
	for _, c := range []struct {
		name          string
		write         func(o *Out)
		plain, styled string
	}{
		{"success", func(o *Out) { o.Success("removed /home/a/.config/layerdeck") },
			"removed /home/a/.config/layerdeck\n",
			"\x1b[32m✓\x1b[0m Removed \x1b[1m/home/a/.config/layerdeck\x1b[0m\n"},
		{"warn", func(o *Out) { o.Warn("the daemon still runs 2.0.0") },
			"the daemon still runs 2.0.0\n",
			"\x1b[33m!\x1b[0m The daemon still runs 2.0.0\n"},
		{"fail", func(o *Out) { o.Fail("FAILED: no manifest") },
			"FAILED: no manifest\n",
			"\x1b[31m✗\x1b[0m FAILED: no manifest\n"},
		{"info", func(o *Out) { o.Info("no daemon runs, so there was nothing to restart") },
			"no daemon runs, so there was nothing to restart\n",
			"\x1b[36mi\x1b[0m No daemon runs, so there was nothing to restart\n"},
		{"line with other words", func(o *Out) {
			o.Line(style.Good, "2.0.0 is the newest. Nothing to do.", "layerdeck 2.0.0 is the newest; nothing")
		},
			"layerdeck 2.0.0 is the newest; nothing\n",
			"\x1b[32m✓\x1b[0m 2.0.0 is the newest. Nothing to do.\n"},
		{"line only styled", func(o *Out) { o.Line(style.Good, "Found 2.0.0", "") },
			"",
			"\x1b[32m✓\x1b[0m Found 2.0.0\n"},
		{"hint", func(o *Out) { o.Hint("see what it does with: " + hint.Command("status")) },
			"see what it does with: /opt/ld/layerdeck status\n",
			"  \x1b[2mSee what it does with: \x1b[0m" + cyan + "/opt/ld/layerdeck status" + reset + "\n"},
		{"error with a fix", func(o *Out) {
			o.Error("layerdeck update: ", "the daemon still runs 2.0.0", Try("Restart it with", restart))
		},
			"layerdeck update: the daemon still runs 2.0.0. Restart it with: /opt/ld/layerdeck service restart\n",
			"\x1b[31m✗\x1b[0m The daemon still runs 2.0.0\n  \x1b[2mTry: restart it with\x1b[0m " + cyan + "/opt/ld/layerdeck service restart" + reset + "\n"},
		{"error without a fix", func(o *Out) { o.Error("layerdeck logs: ", "-n must be 1 to 1000", Fix{}) },
			"layerdeck logs: -n must be 1 to 1000\n",
			"\x1b[31m✗\x1b[0m -n must be 1 to 1000\n"},
		{"heading", func(o *Out) { o.Heading("layerdeck 2.0.0") },
			"layerdeck 2.0.0\n",
			"\x1b[1mlayerdeck 2.0.0\x1b[0m\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var plain, styled bytes.Buffer
			c.write(Plain(&plain))
			c.write(Styled(&styled))
			if plain.String() != c.plain {
				t.Errorf("plain %q, want %q", plain.String(), c.plain)
			}
			if strings.ContainsAny(plain.String(), esc+"\r") {
				t.Errorf("plain holds an escape or a carriage return: %q", plain.String())
			}
			if styled.String() != c.styled {
				t.Errorf("styled %q\nwant %q", styled.String(), c.styled)
			}
		})
	}
}

// A command is coloured to its end: the end of the text, or a comma, full
// stop or bracket after a word, quotes kept whole.
func TestHighlightFindsEachCommand(t *testing.T) {
	useProgram(t)
	st := style.Terminal(true)
	for in, want := range map[string]string{
		"run: /opt/ld/layerdeck update":                                  "run: " + cyan + "/opt/ld/layerdeck update" + reset,
		"with: /opt/ld/layerdeck link, then run: /opt/ld/layerdeck run.": "with: " + cyan + "/opt/ld/layerdeck link" + reset + ", then run: " + cyan + "/opt/ld/layerdeck run" + reset + ".",
		"(see /opt/ld/layerdeck status) now":                             "(see " + cyan + "/opt/ld/layerdeck status" + reset + ") now",
		"run /opt/ld/layerdeck config set token_file '/a b/t'.":          "run " + cyan + "/opt/ld/layerdeck config set token_file '/a b/t'" + reset + ".",
		"no command here":                         "no command here",
		"open /tmp/x.json: denied":                "open \x1b[1m/tmp/x.json\x1b[0m: denied",
		"/opt/ld/layerdeck-bg is another program": "\x1b[1m/opt/ld/layerdeck-bg\x1b[0m is another program",
	} {
		if got := Highlight(st, in); got != want {
			t.Errorf("Highlight(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	if got := Highlight(style.Terminal(false), "run: /opt/ld/layerdeck update"); got != "run: /opt/ld/layerdeck update" {
		t.Errorf("no colour: %q", got)
	}
}

// New is plain for anything but a terminal that takes colour outside CI:
// a buffer here, and --plain.
func TestNewIsPlainOffATerminal(t *testing.T) {
	env := func(string) string { return "" }
	if New(&bytes.Buffer{}, env, false).IsStyled() {
		t.Error("a buffer is styled")
	}
	for name, getenv := range map[string]func(string) string{
		"CI":       func(k string) string { return map[string]string{"CI": "true"}[k] },
		"NO_COLOR": func(k string) string { return map[string]string{"NO_COLOR": "1"}[k] },
		"dumb":     func(k string) string { return map[string]string{"TERM": "dumb"}[k] },
	} {
		if Dressed(style.Terminal(getenv("NO_COLOR") == "" && getenv("TERM") != "dumb"), getenv, false) {
			t.Errorf("%s is dressed", name)
		}
	}
	if Dressed(style.Terminal(true), env, true) {
		t.Error("--plain is dressed")
	}
	if !Dressed(style.Terminal(true), env, false) {
		t.Error("a colour terminal is not dressed")
	}
}
