package main

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
)

// lines are the result lines of a command on stream w, marked and
// coloured in a terminal (package out).
func lines(w io.Writer) *out.Out { return out.New(w, os.Getenv, false) }

// usageError is a wrong command line: the failure, then the usage. Plain
// it is "PREFIXmsg" and the usage, as it always was.
func usageError(stderr io.Writer, prefix, msg, usage string) {
	lines(stderr).Error(prefix, msg, out.Fix{})
	fmt.Fprint(stderr, usage)
}

// updatesReport is this version and the Updates lines, as version and
// update --check print them: plain, "layerdeck HEAD" then the lines
// as text (the setting too with setting); styled, the version as the
// status report heads it and each channel with its mark.
func updatesReport(o *out.Out, head string, r update.Report, setting bool) {
	if !o.IsStyled() {
		fmt.Fprintf(o.Writer(), "layerdeck %s\n", head)
		text := r.ChannelLines()
		if setting {
			text = r.Plain()
		}
		for _, l := range text {
			fmt.Fprintln(o.Writer(), l)
		}
		return
	}
	s := o.Style()
	fmt.Fprintf(o.Writer(), "%s %s\n", s.Bold("layerdeck"), s.Dim(head))
	if setting {
		fmt.Fprintf(o.Writer(), "%s %s\n", s.Check(style.Info), r.Setting)
		if r.Remote != "" {
			fmt.Fprintf(o.Writer(), "%s %s\n", s.Check(r.RemoteLevel), s.Tone(r.RemoteLevel, r.Remote))
		}
	}
	width := 0
	for _, l := range r.Lines {
		width = max(width, len(l.Channel)+1)
	}
	for _, l := range r.Lines {
		text := out.Highlight(s, l.Text)
		if l.Failed {
			text = s.Dim(l.Text)
		}
		fmt.Fprintf(o.Writer(), "%s %s %s\n", s.Check(l.Level), s.Bold(style.Pad(l.Channel, width)), strings.TrimSpace(text))
	}
}
