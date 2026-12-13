// Package tui holds what Layerdeck's full-screen views share: the styles,
// the tab bar, the key help line and a table that fits any width. The
// status screen (`layerdeck` in a terminal) and the setup wizard
// (`layerdeck init`) both build on it, with Bubble Tea.
//
// Colour follows package style: NewStyles(false) (NO_COLOR, TERM=dumb, an
// old console) writes no colour at all, only reverse video for what is
// selected, and the layout is the same either way. Nothing selected or
// focused changes width or weight: a selection is a background (or
// reverse video) and a ▸ in a column kept for it, so nothing moves.
package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/layerdeck/cli/internal/style"
)

// The colours, from the 16 every terminal has, as package style uses them.
var (
	red    = lipgloss.Color("1")
	green  = lipgloss.Color("2")
	yellow = lipgloss.Color("3")
	cyan   = lipgloss.Color("6")
	black  = lipgloss.Color("0")
	grey   = lipgloss.Color("8")
)

// Styles are the looks a view uses. Build them with NewStyles.
type Styles struct {
	// Color is whether the styles write colour.
	Color bool
	// Title is a heading; Dim a label or a note; Good, Warn and Bad a
	// state; Accent a key name or a command.
	Title, Dim, Good, Warn, Bad, Accent lipgloss.Style
	// TabActive and TabIdle are a tab's label; Selected is the selected
	// row of a list. All three have the same width as plain text.
	TabActive, TabIdle, Selected lipgloss.Style
}

// NewStyles is the styles with colour, or with none (NO_COLOR, TERM=dumb):
// then only the selection shows, in reverse video.
func NewStyles(color bool) Styles {
	plain := lipgloss.NewStyle()
	tab := plain.Padding(0, 1)
	if !color {
		return Styles{
			Title: plain, Dim: plain, Good: plain, Warn: plain, Bad: plain, Accent: plain,
			TabActive: tab.Reverse(true), TabIdle: tab, Selected: plain.Reverse(true),
		}
	}
	return Styles{
		Color: true,
		Title: plain.Bold(true), Dim: plain.Faint(true),
		Good: plain.Foreground(green), Warn: plain.Foreground(yellow), Bad: plain.Foreground(red),
		Accent:    plain.Foreground(cyan),
		TabActive: tab.Background(cyan).Foreground(black),
		TabIdle:   tab,
		Selected:  plain.Background(grey),
	}
}

// Tone is text in the colour of level l (Info stays as it is).
func (s Styles) Tone(l style.Level, text string) string {
	switch l {
	case style.Good:
		return s.Good.Render(text)
	case style.Warn:
		return s.Warn.Render(text)
	case style.Bad:
		return s.Bad.Render(text)
	}
	return text
}

// Mark is level l's dot: ● in its colour, ○ dimmed for Info.
func (s Styles) Mark(l style.Level) string {
	if l == style.Info {
		return s.Dim.Render("○")
	}
	return s.Tone(l, "●")
}

// Fit is line cut to width cells, with … where it was cut.
func Fit(line string, width int) string {
	if width <= 0 {
		return ""
	}
	return ansi.Truncate(line, width, "…")
}

// Wrap is text broken into lines of at most width cells, between words
// where it can.
func Wrap(text string, width int) []string {
	if width <= 0 {
		return []string{text}
	}
	return strings.Split(ansi.Wrap(text, width, ""), "\n")
}

// Clip is the height lines of body that show line focus: from the top
// while focus fits, else ending at focus.
func Clip(body []string, height, focus int) []string {
	if height <= 0 || len(body) <= height {
		return body
	}
	start := max(0, min(focus-height+1, len(body)-height))
	return body[start : start+height]
}

// Tabs is a tab bar. Each label shows its number, which selects it.
type Tabs struct {
	Names  []string
	Active int
}

// Next selects the tab after the active one, from the last to the first.
func (t *Tabs) Next() { t.Active = (t.Active + 1) % len(t.Names) }

// Prev selects the tab before the active one, from the first to the last.
func (t *Tabs) Prev() { t.Active = (t.Active + len(t.Names) - 1) % len(t.Names) }

// label is tab i's text, before its style: "1 Overview".
func (t Tabs) label(i int) string {
	return string(rune('1'+i)) + " " + t.Names[i]
}

// place is where a tab sits in the bar: its line and its columns [x0, x1).
type place struct{ line, x0, x1 int }

// layout places the tabs left to right, starting a new line when the next
// one does not fit in width.
func (t Tabs) layout(width int) []place {
	out := make([]place, len(t.Names))
	line, x := 0, 0
	for i := range t.Names {
		w := ansi.StringWidth(t.label(i)) + 2 // the padding
		if x > 0 && x+w > width {
			line, x = line+1, 0
		}
		out[i] = place{line, x, x + w}
		x += w
	}
	return out
}

// View is the bar in width cells, on as many lines as it needs.
func (t Tabs) View(s Styles, width int) string {
	var lines []string
	for i, p := range t.layout(width) {
		if p.line == len(lines) {
			lines = append(lines, "")
		}
		st := s.TabIdle
		if i == t.Active {
			st = s.TabActive
		}
		lines[p.line] += st.Render(t.label(i))
	}
	return strings.Join(lines, "\n")
}

// At is the tab at column x of line y of the bar drawn in width cells.
func (t Tabs) At(width, x, y int) (int, bool) {
	for i, p := range t.layout(width) {
		if p.line == y && x >= p.x0 && x < p.x1 {
			return i, true
		}
	}
	return 0, false
}

// Key is one entry of the key help: the keys and what they do.
type Key struct{ Keys, Help string }

// Help is the key help in width cells: "tab next tab · q quit", broken
// between entries.
func Help(s Styles, width int, keys ...Key) string {
	sep := s.Dim.Render(" · ")
	var lines []string
	line, used := "", 0
	for _, k := range keys {
		text := s.Accent.Render(k.Keys) + " " + s.Dim.Render(k.Help)
		w := ansi.StringWidth(k.Keys) + 1 + ansi.StringWidth(k.Help)
		switch {
		case used == 0:
			line, used = text, w
		case used+3+w <= width:
			line, used = line+sep+text, used+3+w
		default:
			lines = append(lines, line)
			line, used = text, w
		}
	}
	if used > 0 {
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Column is one column of a Table. Min is the narrowest it may get
// before the table stacks its rows; Grow marks the column that gives way
// first; Right aligns it to the right (numbers). Label names a cell that
// does not say what it is ("3" tries) once the rows are stacked and the
// header is gone: "tries 3".
type Column struct {
	Title string
	Min   int
	Grow  bool
	Right bool
	Label string
}

// Table is rows under a header, with the selected row marked ▸ and
// highlighted. Selected is -1 for none. When the columns do not fit at
// their Min widths, each row is stacked instead: its first cell, then the
// others joined by " · ", wrapped. Inline keeps the others on the first
// cell's line, after it padded to its Min, and wraps them under
// themselves: for a list of names and values.
type Table struct {
	Columns  []Column
	Rows     [][]string
	Selected int
	Inline   bool
}

// gap is the space between two columns; mark the selection column.
const (
	gap  = 2
	mark = 2
)

// widths is each column's width in width cells, or nil when the table
// must stack.
func (t Table) widths(width int) []int {
	avail := width - mark - gap*(len(t.Columns)-1)
	need := 0
	for _, c := range t.Columns {
		need += c.Min
	}
	if need > avail {
		return nil
	}
	ws := make([]int, len(t.Columns))
	total := 0
	for i, c := range t.Columns {
		ws[i] = max(c.Min, ansi.StringWidth(c.Title))
		for _, r := range t.Rows {
			if i < len(r) {
				ws[i] = max(ws[i], ansi.StringWidth(r[i]))
			}
		}
		total += ws[i]
	}
	// Too wide: the growing columns give way first, then the widest.
	for pass := 0; pass < 2 && total > avail; pass++ {
		for total > avail {
			best := -1
			for i, c := range t.Columns {
				if ws[i] > c.Min && (pass == 1 || c.Grow) && (best < 0 || ws[i] > ws[best]) {
					best = i
				}
			}
			if best < 0 {
				break
			}
			cut := min(total-avail, ws[best]-t.Columns[best].Min)
			if pass == 1 {
				cut = 1 // one at a time, so the widest columns end up alike
			}
			ws[best] -= cut
			total -= cut
		}
	}
	return ws
}

// lines is the table drawn in width cells, and for each line the row it
// belongs to (-1 for the header).
func (t Table) lines(s Styles, width int) ([]string, []int) {
	var out []string
	var rows []int
	ws := t.widths(width)
	prefix := func(i int) string {
		if i == t.Selected {
			return "▸ "
		}
		return "  "
	}
	pick := func(i int, line string) string {
		if i == t.Selected {
			return s.Selected.Render(ansi.Strip(line))
		}
		return line
	}
	if ws == nil {
		labelled := func(col int, cell string) string {
			if col < len(t.Columns) && t.Columns[col].Label != "" && cell != "" {
				return t.Columns[col].Label + " " + cell
			}
			return cell
		}
		// A stacked row's lines are padded to the width when selected, so
		// the selection is one even block.
		stackedPick := func(i int, line string) string {
			if i == t.Selected {
				line = Fit(line, width)
				line += strings.Repeat(" ", max(0, width-ansi.StringWidth(line)))
			}
			return pick(i, line)
		}
		// An inline row's other cells start after the widest first cell.
		indent := 0
		if len(t.Columns) > 0 {
			indent = t.Columns[0].Min
		}
		for _, r := range t.Rows {
			if len(r) > 0 {
				indent = max(indent, ansi.StringWidth(labelled(0, r[0])))
			}
		}
		indent = min(indent+gap, max(gap, width/2))
		for i, r := range t.Rows {
			first := ""
			if len(r) > 0 {
				first = labelled(0, r[0])
			}
			var rest []string
			for col := 1; col < len(r); col++ {
				if r[col] != "" {
					rest = append(rest, labelled(col, r[col]))
				}
			}
			if t.Inline && len(t.Columns) > 0 {
				head := prefix(i) + first + strings.Repeat(" ", max(1, indent-ansi.StringWidth(first)))
				for j, l := range Wrap(strings.Join(rest, " · "), max(1, width-mark-indent)) {
					if j > 0 {
						head = strings.Repeat(" ", mark+indent)
					}
					out = append(out, stackedPick(i, head+l))
					rows = append(rows, i)
				}
				continue
			}
			out = append(out, stackedPick(i, prefix(i)+Fit(first, width-mark)))
			rows = append(rows, i)
			if len(rest) > 0 {
				for _, l := range Wrap(strings.Join(rest, " · "), width-mark) {
					out = append(out, stackedPick(i, "  "+l))
					rows = append(rows, i)
				}
			}
		}
		return out, rows
	}
	row := func(cells []string) string {
		var b strings.Builder
		for i, c := range t.Columns {
			if i > 0 {
				b.WriteString(strings.Repeat(" ", gap))
			}
			cell := ""
			if i < len(cells) {
				cell = Fit(cells[i], ws[i])
			}
			pad := strings.Repeat(" ", ws[i]-ansi.StringWidth(cell))
			if c.Right {
				b.WriteString(pad + cell)
			} else if i < len(t.Columns)-1 {
				b.WriteString(cell + pad)
			} else {
				b.WriteString(cell)
			}
		}
		return b.String()
	}
	titles := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		titles[i] = c.Title
	}
	out = append(out, "  "+s.Dim.Render(row(titles)))
	rows = append(rows, -1)
	for i, r := range t.Rows {
		out = append(out, pick(i, prefix(i)+row(r)))
		rows = append(rows, i)
	}
	return out, rows
}

// View is the table drawn in width cells.
func (t Table) View(s Styles, width int) string {
	out, _ := t.lines(s, width)
	return strings.Join(out, "\n")
}

// Lines is View as lines, and the first line of the selected row (0 when
// none is selected), for Clip.
func (t Table) Lines(s Styles, width int) ([]string, int) {
	out, rows := t.lines(s, width)
	for i, r := range rows {
		if r == t.Selected && r >= 0 {
			return out, i
		}
	}
	return out, 0
}

// RowAt is the row drawn at line y of the table in width cells, or -1
// (the header, or past the end).
func (t Table) RowAt(width, y int) int {
	_, rows := t.lines(NewStyles(false), width)
	if y < 0 || y >= len(rows) {
		return -1
	}
	return rows[y]
}
