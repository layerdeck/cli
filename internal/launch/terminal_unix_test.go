//go:build linux || darwin

package launch

import (
	"os"
	"testing"
)

func TestDevNullIsNotATerminal(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if st, err := f.Stat(); err != nil || st.Mode()&os.ModeCharDevice == 0 {
		t.Fatalf("%s is not a character device here (%v); the test proves nothing", os.DevNull, err)
	}
	if IsTerminal(f) {
		t.Errorf("IsTerminal(%s) = true: a character device is not a terminal", os.DevNull)
	}
}
