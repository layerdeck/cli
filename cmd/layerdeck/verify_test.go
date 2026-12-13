package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
)

func TestVerifyChecksThisBinaryAgainstItsManifest(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	if err := os.WriteFile(exe, releaseBinary("2.0.0-alpha.3", "layerdeck_linux_amd64"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"verify"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if !strings.HasPrefix(out.String(), "ok: "+exe+" is the released layerdeck_linux_amd64 of layerdeck 2.0.0-alpha.3") {
		t.Errorf("stdout %q", out.String())
	}
	if err := os.WriteFile(exe, []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := run([]string{"verify"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(out.String(), "FAILED: "+exe+" is not the released layerdeck_linux_amd64") ||
		!strings.Contains(out.String(), hint.Command("update", "--to", "2.0.0-alpha.3")) {
		t.Errorf("stdout %q", out.String())
	}
	// update --to the same version installs it again.
	out.Reset()
	if code := run([]string{"update", "--to", "2.0.0-alpha.3"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	out.Reset()
	if code := run([]string{"verify"}, &out, &errOut); code != 0 {
		t.Errorf("after reinstalling: exit %d, stdout %q", code, out.String())
	}
}

func TestVerifySaysPlainlyWhenItsVersionIsNoLongerServed(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.4", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"verify"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(out.String(), "the pre-release channel now serves 2.0.0-alpha.4, not this layerdeck's 2.0.0-alpha.3") {
		t.Errorf("stdout %q", out.String())
	}
}

func TestVerifyOfADevelopmentBuildFails(t *testing.T) {
	r := newReleases(t)
	updateSetup(t, r, "dev", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"verify"}, &out, &errOut); code != 1 || !strings.Contains(out.String(), `a build of version "dev", not a release`) {
		t.Errorf("exit %d, stdout %q", code, out.String())
	}
}
