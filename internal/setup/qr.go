package setup

import (
	"fmt"
	"strings"

	"rsc.io/qr"
)

// quiet is the light border around a QR code, in modules. The standard
// asks for 4; phone cameras read 2, which keeps the code inside a phone's
// width of terminal.
const quiet = 2

// QR is text as a QR code in terminal lines, two rows of modules per line
// with half blocks, or nil when it cannot be encoded. With colour it is
// drawn black on white whatever the terminal's own colours; without, the
// light modules are drawn as blocks in the text colour, which reads on a
// dark terminal.
func QR(text string, color bool) []string {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return nil
	}
	n := code.Size + 2*quiet
	light := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		if x < 0 || y < 0 || x >= code.Size || y >= code.Size {
			return true
		}
		return !code.Black(x, y)
	}
	var out []string
	for y := 0; y < n; y += 2 {
		var b strings.Builder
		for x := 0; x < n; x++ {
			// Past the code's last row is the terminal's own background.
			top, bottom := light(x, y), y+1 < n && light(x, y+1)
			b.WriteString(cell(top, bottom, color, y+1 >= n))
		}
		if color {
			b.WriteString("\x1b[0m")
		}
		out = append(out, b.String())
	}
	return out
}

// cell is one character: the top module and the bottom one. last is the
// half line under the code's last row.
func cell(top, bottom, color, last bool) string {
	if !color {
		switch {
		case top && bottom:
			return "█"
		case top:
			return "▀"
		case bottom:
			return "▄"
		}
		return " "
	}
	fg := "30"
	if top {
		fg = "97"
	}
	bg := "40"
	switch {
	case last:
		bg = "49"
	case bottom:
		bg = "107"
	}
	return fmt.Sprintf("\x1b[%s;%sm▀", fg, bg)
}
