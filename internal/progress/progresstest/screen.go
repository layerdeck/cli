// Package progresstest plays what a live progress display wrote the way a
// terminal does, so a test can check what is left on the screen.
package progresstest

import (
	"strings"
)

// Screen is a terminal's state after raw was written to it: its lines (the
// last one without a newline is kept only when it holds text), whether
// the cursor is shown, and the widest line ever drawn, in runes. It knows
// what package progress writes: \r, \n, ESC[K and ESC[2K (clear the line),
// ESC[?25l and ESC[?25h (hide and show the cursor), and colour (ESC[...m),
// which it drops. Any other escape sequence is an error, returned as the
// sequence.
func Screen(raw string) (lines []string, cursorShown bool, widest int, unknown string) {
	cursorShown = true
	var cur []rune
	col := 0
	put := func(r rune) {
		for len(cur) < col {
			cur = append(cur, ' ')
		}
		if col < len(cur) {
			cur[col] = r
		} else {
			cur = append(cur, r)
		}
		col++
		widest = max(widest, col)
	}
	rs := []rune(raw)
	for i := 0; i < len(rs); i++ {
		switch r := rs[i]; r {
		case '\r':
			col = 0
		case '\n':
			lines = append(lines, strings.TrimRight(string(cur), " "))
			cur, col = nil, 0
		case '\x1b':
			j := i + 1
			if j >= len(rs) || rs[j] != '[' {
				return lines, cursorShown, widest, string(rs[i:min(i+2, len(rs))])
			}
			j++
			for j < len(rs) && (rs[j] < 0x40 || rs[j] > 0x7e) {
				j++
			}
			if j >= len(rs) {
				return lines, cursorShown, widest, string(rs[i:])
			}
			seq := string(rs[i+2 : j+1])
			switch {
			case seq == "K" || seq == "0K":
				if col < len(cur) {
					cur = cur[:col]
				}
			case seq == "2K":
				cur = nil
			case seq == "?25l":
				cursorShown = false
			case seq == "?25h":
				cursorShown = true
			case strings.HasSuffix(seq, "m"):
			default:
				return lines, cursorShown, widest, "\x1b[" + seq
			}
			i = j
		default:
			put(r)
		}
	}
	if s := strings.TrimRight(string(cur), " "); s != "" {
		lines = append(lines, s)
	}
	return lines, cursorShown, widest, ""
}
