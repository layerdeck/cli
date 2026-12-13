package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/printhook"
)

func TestLogsWithNoDaemonNamesWhereTheLogIs(t *testing.T) {
	isolate(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"logs"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "no Layerdeck daemon is running") || !strings.Contains(errOut.String(), "its log is the file "+printhook.LogPath()) {
		t.Errorf("stderr %q", errOut.String())
	}
	if code := run([]string{"logs", "-n", "0"}, &out, &errOut); code != 2 {
		t.Errorf("-n 0: exit %d", code)
	}
}

// -f prints each new line once, and starts over when the daemon did.
func TestFollowingPrintsEachNewLineOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	answers := []struct {
		lines []string
		last  int
	}{{[]string{"c"}, 3}, {nil, 3}, {[]string{"d", "e"}, 5}, {nil, 1}, {[]string{"new run"}, 1}}
	var asked []int
	fetch := func(_ int, after int) ([]string, int, error) {
		asked = append(asked, after)
		if len(answers) == 0 {
			cancel()
			return nil, 0, errors.New("done")
		}
		a := answers[0]
		answers = answers[1:]
		return a.lines, a.last, nil
	}
	var out, errOut bytes.Buffer
	if code := followLogs(ctx, fetch, 2, 0, &out, &errOut); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if out.String() != "c\nd\ne\nnew run\n" {
		t.Errorf("printed %q", out.String())
	}
	if !slices.Equal(asked, []int{2, 3, 3, 5, 0, 1}) {
		t.Errorf("asked after %v", asked)
	}
}
