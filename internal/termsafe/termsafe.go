// Package termsafe makes text from outside the program safe to show in a
// terminal: a printer's announcement, or a config pasted from anywhere.
package termsafe

import (
	"strings"
	"unicode"
)

// Max is the most runes Text keeps.
const Max = 64

// Text drops the control characters a terminal would act on and the format
// characters that change how text reads (a right-to-left override, a
// zero-width space), and shortens what is left to Max runes.
func Text(s string) string {
	s = Clean(s)
	if r := []rune(s); len(r) > Max {
		s = string(r[:Max])
	}
	return s
}

// Clean drops what Text drops, and keeps the length: for text that must
// stay whole, such as an address to open.
func Clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}
