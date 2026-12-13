package problem

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
)

func ids(ps []control.Problem) string {
	var out []string
	for _, p := range ps {
		out = append(out, p.ID)
	}
	return strings.Join(out, ",")
}

func TestForConfigNamesTheFirstThingInTheWay(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "token-not-yet")
	unreadable := filepath.Join(dir, "a-folder")
	if err := os.Mkdir(unreadable, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		cfg  config.Config
		err  error
		want string
	}{
		{"a broken config", config.Config{}, errors.New("not JSON"), ConfigUnreadable},
		{"no token", config.Config{}, nil, NotLinked},
		{"a token file not written yet", config.Config{TokenFile: missing}, nil, NotLinked},
		{"a token file that cannot be read", config.Config{TokenFile: unreadable}, nil, TokenUnreadable},
		{"a token", config.Config{Token: "tok-SECRET"}, nil, ""},
	}
	for _, c := range cases {
		got := ForConfig(c.cfg, c.err)
		if got == nil {
			t.Fatalf("%s: nil, want an empty list at least", c.name)
		}
		if ids(got) != c.want {
			t.Errorf("%s: %q, want %q", c.name, ids(got), c.want)
		}
		for _, p := range got {
			if strings.Contains(p.Summary+p.Fix, "tok-SECRET") {
				t.Errorf("%s: %+v shows the token", c.name, p)
			}
		}
	}
}

func TestFixesAreCommandsForThisBinary(t *testing.T) {
	defer hint.SetProgram("/opt/layerdeck/layerdeck")()
	for _, p := range []control.Problem{Unlinked(), Rejected(), NoDaemon()} {
		if !strings.HasPrefix(p.Fix, "/opt/layerdeck/layerdeck ") {
			t.Errorf("%s: fix %q is not a command for this binary", p.ID, p.Fix)
		}
	}
	if f := Full(500, 500); f.ID != OutboxFull || !strings.Contains(f.Summary, "500 of 500") || !strings.Contains(f.Fix, "/opt/layerdeck/layerdeck outbox") {
		t.Errorf("full: %+v", f)
	}
}

func TestFoldersNamesBoth(t *testing.T) {
	p := Folders("/a/config.v2.json", "/a/state", "/b/config.v2.json", "/b/state")
	for _, want := range []string{"/a/config.v2.json", "/a/state", "/b/config.v2.json", "/b/state"} {
		if !strings.Contains(p.Summary, want) {
			t.Errorf("summary %q lacks %s", p.Summary, want)
		}
	}
}
