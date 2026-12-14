package doctor

import (
	"fmt"
	"io"
	"strings"

	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
)

// nameWidth is the width of the check name column of pretty.
const nameWidth = 10

func level(l Level) style.Level {
	switch l {
	case OK:
		return style.Good
	case Warn:
		return style.Warn
	case Fail:
		return style.Bad
	}
	return style.Info
}

// pretty is the terminal's form of Print: the same checks and fixes, with
// a mark per check and a tally, so a person sees at a glance whether
// anything needs doing.
func pretty(w io.Writer, checks []Check, s style.Style) int {
	code := 0
	counts := map[Level]int{}
	for _, c := range checks {
		counts[c.Level]++
		fmt.Fprintf(w, "%s %s%s\n", s.Check(level(c.Level)), s.Bold(style.Pad(c.Name, nameWidth)), s.Tone(levelTone(c.Level), style.HomeIn(c.Detail)))
		if c.Fix != "" {
			fmt.Fprintf(w, "  %s%s %s\n", strings.Repeat(" ", nameWidth), s.Cyan("fix"), out.Highlight(s, c.Fix))
		}
		if c.Level == Fail {
			code = 1
		}
	}
	fmt.Fprintln(w)
	switch {
	case counts[Fail] > 0 || counts[Warn] > 0:
		var parts []string
		if n := counts[Fail]; n > 0 {
			parts = append(parts, s.Red(plural(n, "failure", "failures")))
		}
		if n := counts[Warn]; n > 0 {
			parts = append(parts, s.Yellow(plural(n, "warning", "warnings")))
		}
		mark := style.Warn
		if counts[Fail] > 0 {
			mark = style.Bad
		}
		fmt.Fprintf(w, "%s %s %s\n", s.Check(mark), strings.Join(parts, ", "), s.Dim(fmt.Sprintf("of %d checks", len(checks))))
	default:
		fmt.Fprintf(w, "%s %s\n", s.Check(style.Good), s.Green(fmt.Sprintf("All %d checks passed", len(checks))))
	}
	return code
}

// levelTone colours only a detail that needs attention; a passing one
// stays plain so the marks carry the colour.
func levelTone(l Level) style.Level {
	switch l {
	case Warn:
		return style.Warn
	case Fail:
		return style.Bad
	}
	return style.Info
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
