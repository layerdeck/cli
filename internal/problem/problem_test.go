package problem

import (
	"errors"
	"fmt"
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
		{"a token", config.Config{Token: "tok"}, nil, ""},
	}
	for _, c := range cases {
		got := ForConfig(c.cfg, c.err)
		if got == nil {
			t.Fatalf("%s: nil, want an empty list at least", c.name)
		}
		if ids(got) != c.want {
			t.Errorf("%s: %q, want %q", c.name, ids(got), c.want)
		}
	}
}

// load loads a config file holding body, the way the daemon does.
func load(t *testing.T, body string) (config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.v2.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	defer config.SetPath(path)()
	return config.Load()
}

func TestNoProblemShowsTheToken(t *testing.T) {
	const secret = "tok-SECRET-0003"
	dir := t.TempDir()
	folder := filepath.Join(dir, "a-folder")
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "token")
	if err := os.WriteFile(locked, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o600) })

	type check struct {
		name string
		cfg  config.Config
		err  error
	}
	broken, brokenErr := load(t, `{"version": 2, "token": "`+secret+`", "server": `)
	newer, newerErr := load(t, `{"version": 99, "token": "`+secret+`"}`)
	checks := []check{
		{"a broken config holding a token", broken, brokenErr},
		{"a newer config holding a token", newer, newerErr},
		{"a token beside a token file that cannot be read", config.Config{Token: secret, TokenFile: folder}, nil},
	}
	if _, err := os.ReadFile(locked); err != nil {
		checks = append(checks, check{"a token file this user cannot read", config.Config{TokenFile: locked}, nil})
	} else {
		t.Log("this user reads a mode 0 file (root, or Windows); the locked token file case is skipped")
	}
	for _, c := range checks {
		got := ForConfig(c.cfg, c.err)
		if len(got) == 0 {
			t.Fatalf("%s: no problem, so nothing is checked", c.name)
		}
		for _, p := range got {
			if strings.Contains(p.Summary+p.Fix, secret) {
				t.Errorf("%s: %+v shows the token", c.name, p)
			}
		}
	}
}

func TestConfigFixMatchesTheCause(t *testing.T) {
	defer hint.SetProgram("/opt/layerdeck/layerdeck")()
	path := filepath.Join(t.TempDir(), "config.v2.json")

	newer := Config(fmt.Errorf("loading: %w", &config.NewerError{Path: path, Version: 9}))
	if newer.ID != ConfigUnreadable || !strings.Contains(newer.Summary, path) || !strings.Contains(newer.Summary, "version 9") {
		t.Errorf("newer: %+v", newer)
	}
	if !strings.Contains(newer.Fix, "/opt/layerdeck/layerdeck update") || strings.Contains(newer.Fix, "replace") {
		t.Errorf("newer: fix %q, want updating layerdeck, never replacing a valid config", newer.Fix)
	}
	if strings.Contains(newer.Summary, "update this one") {
		t.Errorf("newer: summary %q gives a second fix", newer.Summary)
	}

	broken := Config(&config.BrokenError{Path: path, Err: errors.New("unexpected end of JSON input")})
	if broken.ID != ConfigUnreadable || !strings.Contains(broken.Summary, path) || !strings.Contains(broken.Summary, "unexpected end of JSON input") {
		t.Errorf("broken: %+v", broken)
	}
	if !strings.Contains(broken.Fix, "fix or replace "+path) {
		t.Errorf("broken: fix %q, want fixing or replacing %s", broken.Fix, path)
	}
	if strings.Contains(broken.Summary, "fix it or delete it") {
		t.Errorf("broken: summary %q gives a second fix", broken.Summary)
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

func TestNotRunningNamesTheFixForThisComputersService(t *testing.T) {
	defer hint.SetProgram("/opt/layerdeck/layerdeck")()
	const log = "/opt/layerdeck/layerdeck_print.log"
	for _, c := range []struct {
		svc      control.Service
		id, fix  string
		inReason string
	}{
		{control.Service{}, DaemonNotRunning, "/opt/layerdeck/layerdeck run", "not running"},
		{control.Service{Manager: "none", State: "missing"}, DaemonNotRunning, "/opt/layerdeck/layerdeck run", "not running"},
		{control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "missing"}, ServiceMissing,
			"/opt/layerdeck/layerdeck service install", "no service starts it"},
		{control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed"}, ServiceStopped,
			"start it with: /opt/layerdeck/layerdeck service restart. If it stops again, see why in " + log, "layerdeck.service is installed"},
		{control.Service{Manager: "launchd", Unit: "app.layerdeck.layerdeck", State: "managed"}, ServiceStopped,
			"/opt/layerdeck/layerdeck service restart", "app.layerdeck.layerdeck is installed"},
		{control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Running: true}, DaemonNotRunning,
			"check again with: /opt/layerdeck/layerdeck status", "runs, but no daemon answers"},
	} {
		p := NotRunning(c.svc, log)
		if p.ID != c.id || !strings.Contains(p.Fix, c.fix) || !strings.Contains(p.Summary, c.inReason) {
			t.Errorf("%+v: %+v", c.svc, p)
		}
	}
	if p := NotRunning(control.Service{Manager: "systemd", State: "installed"}, ""); strings.Contains(p.Fix, "see why") {
		t.Errorf("no log, but %q", p.Fix)
	}
}
