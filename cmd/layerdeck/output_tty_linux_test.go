package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
)

// ttyRun runs a command with stdout and stderr a terminal, and returns
// what the terminal shows and the bytes it got.
func ttyRun(t *testing.T, want int, args ...string) ([]string, string) {
	t.Helper()
	term := openTTY(t, 200)
	if code := run(args, term.tty, term.tty); code != want {
		t.Fatalf("%q: exit %d, want %d", args, code, want)
	}
	raw := term.raw(t)
	return screenOf(t, raw), raw
}

// plainRun runs a command with stdout and stderr buffers.
func plainRun(t *testing.T, args ...string) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	run(args, &stdout, &stderr)
	return stdout.String(), stderr.String()
}

func checkScreen(t *testing.T, name string, got, want []string, raw string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s: screen\n got %q\nwant %q", name, got, want)
	}
	if !strings.Contains(raw, "\x1b[") {
		t.Errorf("%s: no colour in %q", name, raw)
	}
}

func checkPlain(t *testing.T, name, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: plain\n got %q\nwant %q", name, got, want)
	}
	if strings.ContainsAny(got, "\x1b\r") {
		t.Errorf("%s: plain holds an escape or a carriage return: %q", name, got)
	}
}

// update on the newest release: a done mark in a terminal, the line it
// always printed to a pipe.
func TestUpdateOnTheNewestInATerminal(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	lines, raw := ttyRun(t, 0, "update")
	checkScreen(t, "update", lines, []string{"✓ 2.0.0-alpha.3 is the newest on the pre-release channel. Nothing to do."}, raw)
	stdout, _ := plainRun(t, "update")
	checkPlain(t, "update", stdout, "layerdeck 2.0.0-alpha.3 is the newest on the pre-release channel. Nothing to do\n")
}

// config set: a done mark with the value; a failure gets the failure
// mark, and its fix a Try line.
func TestConfigSetInATerminal(t *testing.T) {
	cfgPath, _ := isolate(t)
	t.Cleanup(config.SetPath(cfgPath))
	lines, raw := ttyRun(t, 0, "config", "set", "auto_update", "true")
	checkScreen(t, "config set", lines, []string{"✓ Set auto_update = true"}, raw)
	stdout, _ := plainRun(t, "config", "set", "auto_update", "true")
	checkPlain(t, "config set", stdout, "auto_update = true\n")

	lines, raw = ttyRun(t, 1, "config", "set", "nope", "1")
	checkScreen(t, "config set nope", lines, []string{`✗ There is no setting "nope". See them all with: ` + hint.Command("config", "--help")}, raw)
	if !strings.Contains(raw, "\x1b[36m"+hint.Command("config", "--help")+"\x1b[0m") {
		t.Errorf("the command is not coloured: %q", raw)
	}
	_, stderr := plainRun(t, "config", "set", "nope", "1")
	checkPlain(t, "config set nope", stderr, `layerdeck config set nope: there is no setting "nope". See them all with: `+hint.Command("config", "--help")+"\n")
}

// logs with no daemon: a note and where the log is, dim, under it.
func TestLogsWithNoDaemonInATerminal(t *testing.T) {
	isolate(t)
	lines, raw := ttyRun(t, 1, "logs")
	if len(lines) != 2 || lines[0] != "i No Layerdeck daemon is running, so no recent lines are kept" ||
		!strings.HasPrefix(lines[1], "  Its log is the file ") {
		t.Errorf("screen %q", lines)
	}
	if !strings.Contains(raw, "\x1b[2m") {
		t.Errorf("the hint is not dim: %q", raw)
	}
	_, stderr := plainRun(t, "logs")
	if !strings.HasPrefix(stderr, "no Layerdeck daemon is running, so no recent lines are kept. Its log is the file ") {
		t.Errorf("plain %q", stderr)
	}
}

// A usage error: the failure mark, then the usage as it is.
func TestAUsageErrorInATerminal(t *testing.T) {
	isolate(t)
	lines, _ := ttyRun(t, 2, "verify", "--nope")
	if len(lines) < 2 || lines[0] != `✗ Unknown argument "--nope"` || lines[1] != "usage: layerdeck verify" {
		t.Errorf("screen %q", lines)
	}
	_, stderr := plainRun(t, "verify", "--nope")
	if !strings.HasPrefix(stderr, "layerdeck verify: unknown argument \"--nope\"\nusage: layerdeck verify\n") {
		t.Errorf("plain %q", stderr)
	}
}

// --plain keeps a terminal plain: no mark, no colour.
func TestPlainInATerminalIsPlain(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	_, raw := ttyRun(t, 0, "update", "--plain")
	checkPlain(t, "update --plain", raw, "layerdeck 2.0.0-alpha.3 is the newest on the pre-release channel. Nothing to do\n")
	for name, value := range map[string]string{"NO_COLOR": "1", "CI": "true", "TERM": "dumb"} {
		term := openTTY(t, 200)
		t.Setenv(name, value)
		if code := run([]string{"update"}, term.tty, term.tty); code != 0 {
			t.Fatalf("%s: exit %d", name, code)
		}
		checkPlain(t, name, term.raw(t), "layerdeck 2.0.0-alpha.3 is the newest on the pre-release channel. Nothing to do\n")
	}
}
