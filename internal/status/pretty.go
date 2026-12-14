package status

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/watcher"
)

// labelWidth is the width of the label column of Pretty.
const labelWidth = 10

// Pretty is the report for a person at a terminal: a coloured mark per
// part, times as how long ago, and the problems with their fixes at the
// end. It says what Text says; Text stays the form for pipes and logs.
func Pretty(st control.Status, now time.Time, s style.Style) string {
	var b strings.Builder
	row := func(l style.Level, label, text string, extra ...string) {
		line := s.Mark(l) + " " + s.Bold(style.Pad(label, labelWidth)) + text
		if rest := joinNonEmpty(extra); rest != "" {
			line += "  " + s.Dim(rest)
		}
		b.WriteString(line + "\n")
	}

	fmt.Fprintf(&b, "%s %s\n\n", s.Bold("Layerdeck"), s.Dim(st.Version))

	if st.Daemon == control.Running {
		row(style.Good, "Daemon", "running"+forText(st.StartedAt, now),
			"pid "+strconv.Itoa(st.PID), "run "+short(st.RunID))
	} else {
		row(style.Bad, "Daemon", s.Red("not running"))
	}
	if svc := st.Service; svc.Manager != "" {
		level := style.Warn
		if svc.Running {
			level = style.Good
		}
		row(level, "Service", s.Tone(level, ServiceText(svc)), style.Home(svc.Path))
	}

	tokenLevel, token := style.Good, "token set"
	if st.Token != control.Set {
		tokenLevel, token = style.Bad, s.Red("token not set")
	}
	row(tokenLevel, "Server", Host(st.Server), token)

	l := st.Listener
	listener := s.Tone(ListenerLevel(l.State), Words(l.State)) + forText(l.Since, now)
	var listenerExtra []string
	if l.Detail != "" {
		listenerExtra = append(listenerExtra, l.Detail)
	}
	if ago := style.Ago(l.LastTest, now); ago != "" {
		listenerExtra = append(listenerExtra, "last Test "+ago+" ago")
	}
	row(ListenerLevel(l.State), "Listener", listener, listenerExtra...)

	o := st.Outbox
	outboxLevel, outbox := style.Good, "empty"
	if o.Waiting > 0 || o.Rejected > 0 {
		outboxLevel = style.Warn
		outbox = s.Yellow(fmt.Sprintf("%d waiting", o.Waiting))
		if o.Rejected > 0 {
			outboxLevel = style.Bad
			outbox += ", " + s.Red(fmt.Sprintf("%d rejected", o.Rejected))
		}
	}
	var outboxExtra []string
	if in := style.Until(o.NextTry, now); in != "" {
		if in == "now" {
			outboxExtra = append(outboxExtra, "next try now")
		} else {
			outboxExtra = append(outboxExtra, "next try in "+in)
		}
	}
	if o.LastError != "" {
		outboxExtra = append(outboxExtra, o.LastError)
	}
	row(outboxLevel, "Outbox", outbox, outboxExtra...)

	if st.Update.Channel != "" { // a report without it names no channel
		u := Updates(st, now)
		row(u.Level, "Updates", u.Setting)
		if u.Remote != "" {
			b.WriteString(strings.Repeat(" ", labelWidth+2) + s.Tone(u.RemoteLevel, u.Remote) + "\n")
		}
		for _, l := range u.Lines {
			text := l.Text
			switch {
			case l.Level == style.Warn:
				text = s.Yellow(text)
			case l.Failed:
				text = s.Dim(text)
			}
			b.WriteString(strings.Repeat(" ", labelWidth+2) + style.Pad(l.Channel, updateChannelWidth) + text + "\n")
		}
	}

	rl, rt := Reports(st.Reports, st.Daemon == control.Running)
	row(rl, "Reports", s.Tone(rl, rt))

	b.WriteString("\n" + s.Bold("Printers") + "\n")
	if len(st.Printers) == 0 {
		b.WriteString("  " + s.Dim("none followed") + "\n")
	}
	width := 0
	for _, p := range st.Printers {
		width = max(width, len([]rune(PrinterName(p.Name))))
	}
	for _, p := range st.Printers {
		lv := PrinterLevel(p.State)
		line := "  " + s.Mark(lv) + " " + style.Pad(PrinterName(p.Name), width+2) +
			s.Tone(lv, Words(p.State)) + forText(p.Since, now)
		if p.Detail != "" {
			line += "  " + s.Dim(p.Detail)
		}
		if job := JobText(p.Job); job != "" {
			line += "  " + job
		}
		b.WriteString(line + "\n")
	}

	b.WriteString("\n")
	if len(st.Problems) == 0 {
		b.WriteString(s.Check(style.Good) + " " + s.Green("No problems") + "\n")
	} else {
		n := "1 problem"
		if len(st.Problems) > 1 {
			n = strconv.Itoa(len(st.Problems)) + " problems"
		}
		b.WriteString(s.Check(style.Bad) + " " + s.Bold(s.Red(n)) + "\n")
		for _, p := range st.Problems {
			b.WriteString("  " + s.Red("•") + " " + p.Summary + "\n")
			if p.Fix != "" {
				b.WriteString("    " + s.Cyan("fix") + " " + out.Highlight(s, p.Fix) + "\n")
			}
		}
	}

	b.WriteString("\n" + s.Dim("config "+style.Home(st.Config)) + "\n")
	return b.String()
}

// updateChannelWidth is the width of the channel column of the Updates
// lines: "pre-release" and two spaces.
const updateChannelWidth = 13

// Updates is the Updates lines for st: the setting and each channel's
// newest release, the followed one first.
func Updates(st control.Status, now time.Time) update.Report {
	return update.Describe(update.Facts{Status: st.Update, Current: st.Version,
		Daemon: st.Daemon == control.Running, Now: now})
}

// forText is " for 12m" for a part's since, or "" when it is unknown.
func forText(since string, now time.Time) string {
	if ago := style.Ago(since, now); ago != "" {
		return " for " + ago
	}
	return ""
}

// ListenerLevel is how the listener's state reads: connected is good,
// on its way a warning, anything else bad.
func ListenerLevel(state string) style.Level {
	switch state {
	case listen.StateConnected:
		return style.Good
	case listen.StateConnecting, listen.StateRetrying, daemon.StateStarting:
		return style.Warn
	}
	return style.Bad
}

// PrinterLevel is how a printer watcher's state reads: connected is
// good, connecting or paused a warning, anything else bad.
func PrinterLevel(state string) style.Level {
	switch state {
	case watcher.StateConnected:
		return style.Good
	case watcher.StateConnecting, daemon.StateStarting, daemon.StatePaused:
		return style.Warn
	}
	return style.Bad
}

// PrinterName drops the worker prefix: the section already says Printers.
func PrinterName(name string) string {
	return strings.TrimPrefix(name, "printer/")
}

// Words is a state id as words: access_refused is "access refused".
func Words(state string) string {
	if state == "" {
		return "unknown"
	}
	return strings.ReplaceAll(state, "_", " ")
}

// Host is the server without its scheme.
func Host(server string) string {
	return strings.TrimPrefix(server, "https://")
}

// short is the first 8 characters of a run id; enough to tell runs apart.
func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func joinNonEmpty(parts []string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

// Reports is the Reports line: how the server took the daemon's last
// health report, and whether crash reports are on. daemon says whether a
// daemon answered: only a daemon sends health.
func Reports(r control.Reports, daemon bool) (style.Level, string) {
	level, health := style.Info, "health not sent yet"
	switch {
	case !daemon:
		health = "health not sent, the daemon is not running"
	case r.Health == control.HealthOK:
		level, health = style.Good, "health OK"
	case r.Health == control.HealthTooOld:
		health = "health not taken, the server is too old"
	case r.Health == control.HealthUnreachable:
		level, health = style.Warn, "health not sent, could not reach the server"
	case r.Health == control.HealthRefused:
		level, health = style.Warn, "health refused by the server"
	case r.Health == control.HealthLimited:
		health = "health held back, the server asked to wait"
	}
	crashes := "crash reports off"
	if r.CrashReports {
		crashes = "crash reports on"
	}
	return level, health + ", " + crashes
}
