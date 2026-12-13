package termsafe

import (
	"strings"
	"testing"
)

func TestTextDropsControlsAndFormatCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"Bench":                          "Bench",
		"x\x1b]0;pwned\x07y":             "x]0;pwnedy",
		"\x1b[2Jevil\u202egnp.exe\u200b": "[2Jevilgnp.exe",
		"C\u200e1\ufeff2\r\n":            "C12",
		"Ünïcødé stays":                  "Ünïcødé stays",
		strings.Repeat("é", Max+5):       strings.Repeat("é", Max),
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}
