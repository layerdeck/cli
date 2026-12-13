package testenv

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

// The control pipe's name is not a path, so no temp folder covers it: a
// run gets a pipe of its own on Windows, and nothing elsewhere.
func TestTheControlPipeIsTheRunsOwn(t *testing.T) {
	v, ok := os.LookupEnv("LAYERDECK_PIPE")
	if runtime.GOOS != "windows" {
		if ok {
			t.Errorf("LAYERDECK_PIPE is set to %q off Windows", v)
		}
		return
	}
	if !strings.HasPrefix(v, `\\.\pipe\layerdeck-test-`) {
		t.Errorf("LAYERDECK_PIPE = %q, want a test pipe", v)
	}
}
