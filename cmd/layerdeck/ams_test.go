package main

import (
	"bytes"
	"strings"
	"testing"
)

// ams is a command, never a G-code path, and its help is its own.
func TestAMSIsACommand(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"ams", "--help"}, &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "usage: layerdeck ams") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
	if !known("ams") || slicerCall([]string{"ams", "--dry-run"}) {
		t.Error("ams is taken for a G-code path")
	}
}
