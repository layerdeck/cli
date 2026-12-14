package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

// asTerminal makes version take its output for a terminal.
func asTerminal(t *testing.T) {
	t.Helper()
	old := versionTerminal
	versionTerminal = func(io.Writer) bool { return true }
	t.Cleanup(func() { versionTerminal = old })
}

// withStateFolder makes the state folder, so a look is kept.
func withStateFolder(t *testing.T) {
	t.Helper()
	if _, err := state.Ensure(); err != nil {
		t.Fatal(err)
	}
}

func runOK(t *testing.T, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(args, &out, &errOut); code != 0 || errOut.String() != "" {
		t.Fatalf("%q: exit %d, stderr %q", args, code, errOut.String())
	}
	return out.String()
}

// A pipe or a file gets the bare version, as before, and the website is
// not asked: install.sh and install.ps1 read this line.
func TestVersionOutsideATerminalIsTheBareVersion(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	for _, name := range []string{"version", "--version"} {
		if got := runOK(t, name); got != "2.0.0-alpha.2\n" {
			t.Errorf("%s: stdout %q", name, got)
		}
		commit, date := version.Build()
		if got, want := runOK(t, name, "-v"), "2.0.0-alpha.2 (commit "+commit+", "+date+")\n"; got != want {
			t.Errorf("%s -v: stdout %q, want %q", name, got, want)
		}
	}
	if r.manifestReads() != 0 {
		t.Errorf("version in a pipe asked the website %d times", r.manifestReads())
	}
}

func TestVersionInATerminalSaysANewerReleaseIsOut(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	asTerminal(t)
	want := "layerdeck 2.0.0-alpha.2\n" +
		"pre-release  2.0.0-alpha.3 available, run " + hint.Command("update") + "\n" +
		"stable       none published yet\n"
	for _, name := range []string{"version", "--version"} {
		if got := runOK(t, name); got != want {
			t.Errorf("%s: stdout %q, want %q", name, got, want)
		}
	}
	commit, date := version.Build()
	if got := runOK(t, "version", "-v"); !strings.HasPrefix(got, "layerdeck 2.0.0-alpha.2 (commit "+commit+", "+date+")\npre-release  ") {
		t.Errorf("-v: stdout %q", got)
	}
}

func TestVersionInATerminalSaysLatest(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	asTerminal(t)
	want := "layerdeck 2.0.0-alpha.3\n" +
		"pre-release  2.0.0-alpha.3, latest\n" +
		"stable       none published yet\n"
	if got := runOK(t, "version"); got != want {
		t.Errorf("stdout %q, want %q", got, want)
	}
}

// A newer release on the channel not followed says how to switch.
func TestVersionNamesANewerReleaseOnTheOtherChannel(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{UpdateChannel: update.Stable})
	asTerminal(t)
	want := "layerdeck 2.0.0-alpha.2\n" +
		"stable       none published yet\n" +
		"pre-release  2.0.0-alpha.3 available, switch with " + hint.Command("config", "set", "update_channel", "pre-release") + "\n"
	if got := runOK(t, "version"); got != want {
		t.Errorf("stdout %q, want %q", got, want)
	}
}

// --short is the bare version in a terminal too, and asks nothing.
func TestVersionShortIsTheBareVersion(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	asTerminal(t)
	if got := runOK(t, "version", "--short"); got != "2.0.0-alpha.2\n" {
		t.Errorf("stdout %q", got)
	}
	if r.manifestReads() != 0 {
		t.Errorf("--short asked the website")
	}
}

// --offline never asks: it shows the last look, or that none was made.
func TestVersionOfflineShowsTheLastLook(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	asTerminal(t)
	if got, want := runOK(t, "version", "--offline"), "layerdeck 2.0.0-alpha.2\npre-release  not checked yet\nstable       none published yet\n"; got != want {
		t.Errorf("no look yet: stdout %q, want %q", got, want)
	}
	if r.manifestReads() != 0 {
		t.Fatalf("--offline asked the website")
	}
	withStateFolder(t)
	runOK(t, "version") // a look, kept
	reads := r.manifestReads()
	old := timeNow
	timeNow = func() time.Time { return time.Now().Add(time.Hour) }
	t.Cleanup(func() { timeNow = old })
	got := runOK(t, "version", "--offline")
	if !strings.Contains(got, "pre-release  2.0.0-alpha.3 available, run ") || r.manifestReads() != reads {
		t.Errorf("an hour on, --offline: stdout %q, %d reads", got, r.manifestReads()-reads)
	}
}

// A look stands update.LookFor: within it the kept answer, after it a
// fresh one.
func TestVersionAsksAgainOnlyOnceTheLookIsOld(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	withStateFolder(t)
	asTerminal(t)
	first := runOK(t, "version")
	if r.manifestReads() != 2 {
		t.Fatalf("first look read %d manifests, want both channels", r.manifestReads())
	}
	r.publish("2.0.0-alpha.4", true)
	if got := runOK(t, "version"); got != first || r.manifestReads() != 2 {
		t.Errorf("within %s: stdout %q, %d reads, want the kept answer %q", update.LookFor, got, r.manifestReads(), first)
	}
	old := timeNow
	timeNow = func() time.Time { return time.Now().Add(update.LookFor) }
	t.Cleanup(func() { timeNow = old })
	got := runOK(t, "version")
	if !strings.Contains(got, "pre-release  2.0.0-alpha.4 available") || r.manifestReads() != 4 {
		t.Errorf("after %s: stdout %q, %d reads", update.LookFor, got, r.manifestReads())
	}
}

// A website that does not answer holds version only for versionLookLimit,
// then the last answer is shown with when it was read, or that it could
// not be reached.
func TestVersionFallsBackWhenTheWebsiteDoesNotAnswer(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	asTerminal(t)
	oldLimit := versionLookLimit
	versionLookLimit = 300 * time.Millisecond
	t.Cleanup(func() { versionLookLimit = oldLimit })
	r.hang()
	host := strings.TrimPrefix(r.srv.URL, "https://")

	start := time.Now()
	got := runOK(t, "version")
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("version waited %s for a website that does not answer", took)
	}
	if want := "pre-release  couldn't reach " + host + "\n"; !strings.Contains(got, want) {
		t.Errorf("no answer yet: stdout %q lacks %q", got, want)
	}

	// The last good answer, two hours old.
	earlier := time.Now().Add(-2 * time.Hour)
	l := update.Noted(update.Looks{}, r.srv.URL, update.PreRelease, release.Manifest{Version: "2.0.0-alpha.3"}, nil, earlier)
	l = update.Noted(l, r.srv.URL, update.Stable, release.Manifest{}, &update.NoReleaseError{Channel: update.Stable}, earlier)
	if err := update.WriteLooks(l); err != nil {
		t.Fatal(err)
	}
	got = runOK(t, "version")
	if want := "pre-release  couldn't reach " + host + ", checked 2h ago: 2.0.0-alpha.3 available, run "; !strings.Contains(got, want) {
		t.Errorf("with a kept answer: stdout %q lacks %q", got, want)
	}
}

func TestVersionJSON(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	var v versionJSON
	if err := json.Unmarshal([]byte(runOK(t, "version", "--json")), &v); err != nil {
		t.Fatal(err)
	}
	if v.Version != "2.0.0-alpha.2" || v.Channel != update.PreRelease || !v.UpdateAvailable || v.Site != r.srv.URL || len(v.Channels) != 2 {
		t.Fatalf("json %+v", v)
	}
	if c := v.Channels[0]; c.Channel != update.PreRelease || c.Latest != "2.0.0-alpha.3" || !strings.HasPrefix(c.Text, "2.0.0-alpha.3 available") {
		t.Errorf("pre-release %+v", c)
	}
	if c := v.Channels[1]; c.Channel != update.Stable || c.Text != "none published yet" {
		t.Errorf("stable %+v", c)
	}
}

func TestVersionRefusesUnknownArguments(t *testing.T) {
	for _, args := range [][]string{{"version", "--nope"}, {"version", "--json", "--short"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage: layerdeck version") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
}
