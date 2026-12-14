package status

import (
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/style"
)

func TestPrettyShowsEveryPartWithHowLongAndTheFixes(t *testing.T) {
	now := time.Date(2026, 12, 3, 8, 12, 0, 0, time.UTC)
	st := control.Status{
		Daemon: control.Running, Version: "2.0.0-alpha.2", RunID: "0123456789abcdef", PID: 4242, StartedAt: "2026-12-03T08:00:00Z",
		Config: "/home/me/.config/layerdeck/config.v2.json", Server: "https://api.layerdeck.net", Token: control.Set,
		Listener: control.Part{Name: "listener", State: "connected", Since: "2026-12-03T08:00:01Z", LastTest: "2026-12-03T08:10:00Z"},
		Outbox:   control.OutboxStatus{Waiting: 2, Rejected: 1, NextTry: "2026-12-03T08:12:30Z", LastError: "the server answered 503"},
		Reports:  control.Reports{Health: control.HealthOK, CrashReports: true},
		Printers: []control.Part{
			{Name: "printer/22E8BJ632001431", State: "connected", Since: "2026-12-03T06:00:00Z"},
			{Name: "printer/P1S", State: "access_refused", Detail: "type the code on its screen"},
		},
		Problems: []control.Problem{{ID: "outbox_full", Summary: "the outbox is full", Fix: "/opt/ld/layerdeck outbox"}},
	}
	want := "Layerdeck 2.0.0-alpha.2\n\n" +
		"● Daemon    running for 12m  pid 4242, run 01234567\n" +
		"● Server    api.layerdeck.net  token set\n" +
		"● Listener  connected for 11m  last Test 2m ago\n" +
		"● Outbox    2 waiting, 1 rejected  next try in 30s, the server answered 503\n" +
		"● Reports   health OK, crash reports on\n" +
		"\nPrinters\n" +
		"  ● 22E8BJ632001431  connected for 2h 12m\n" +
		"  ● P1S              access refused  type the code on its screen\n" +
		"\n✗ 1 problem\n" +
		"  • the outbox is full\n" +
		"    fix /opt/ld/layerdeck outbox\n" +
		"\nconfig /home/me/.config/layerdeck/config.v2.json\n"
	if got := Pretty(st, now, style.Terminal(false)); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	st.Daemon, st.Problems, st.Printers, st.Outbox = control.NotRunning, nil, nil, control.OutboxStatus{}
	got := Pretty(st, now, style.Terminal(false))
	for _, part := range []string{"● Daemon    not running\n", "● Outbox    empty\n", "  none followed\n", "✓ No problems\n"} {
		if !strings.Contains(got, part) {
			t.Errorf("missing %q in\n%s", part, got)
		}
	}
}

// A printer another command uses for a while is not a failure.
func TestPrettyShowsAPausedPrinterAsPassing(t *testing.T) {
	st := control.Status{Daemon: control.Running, Token: control.Set,
		Printers: []control.Part{{Name: "printer/A", State: daemon.StatePaused, Detail: daemon.PausedDetail}}}
	got := Pretty(st, time.Now(), style.Terminal(true))
	if !strings.Contains(got, "\x1b[33mpaused\x1b[0m") || !strings.Contains(got, daemon.PausedDetail) {
		t.Errorf("got %q", got)
	}
}

func TestPrettyColoursByState(t *testing.T) {
	st := control.Status{Daemon: control.Running, Token: control.Set,
		Printers: []control.Part{{Name: "printer/A", State: "failed"}}}
	got := Pretty(st, time.Now(), style.Terminal(true))
	if !strings.Contains(got, "\x1b[31mfailed\x1b[0m") || !strings.Contains(got, "\x1b[32m●\x1b[0m") {
		t.Errorf("got %q", got)
	}
}

func TestPrettyShowsTheService(t *testing.T) {
	st := control.Status{Daemon: control.Running, Token: control.Set,
		Service: control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Running: true, Path: "/u/layerdeck.service"}}
	got := Pretty(st, time.Now(), style.Terminal(false))
	if !strings.Contains(got, "● Service   layerdeck.service (systemd), running  /u/layerdeck.service\n") {
		t.Errorf("got\n%s", got)
	}
	st.Service = control.Service{}
	if got := Pretty(st, time.Now(), style.Terminal(false)); strings.Contains(got, "Service") {
		t.Errorf("a report without a service shows one:\n%s", got)
	}
}

// Updates is the setting and a line per channel, the followed one first,
// in the status screen's words.
func TestPrettyShowsEachChannelsNewestRelease(t *testing.T) {
	now := time.Date(2026, 12, 3, 8, 12, 0, 0, time.UTC)
	at := "2026-12-03T08:10:00Z"
	st := control.Status{Daemon: control.Running, Version: "2.0.0-alpha.2",
		Update: control.UpdateStatus{AutoUpdate: false, Channel: "pre-release", Site: "https://www.layerdeck.net",
			Channels: []control.ChannelRelease{
				{Channel: "stable", None: true, CheckedAt: at, TriedAt: at},
				{Channel: "pre-release", Latest: "2.0.0-alpha.3", CheckedAt: at, TriedAt: at},
			}}}
	got := Pretty(st, now, style.Terminal(false))
	want := "● Updates   auto-update off, pre-release channel\n" +
		"            pre-release  2.0.0-alpha.3 available, run "
	if !strings.Contains(got, want) || !strings.Contains(got, "            stable       none published yet\n") {
		t.Errorf("got\n%s", got)
	}
	if text := Text(st); !strings.Contains(text, "Updates   auto-update off, pre-release channel\n          pre-release  2.0.0-alpha.3 available, run ") {
		t.Errorf("text\n%s", text)
	}
}

func TestTheReportsLineSaysHowTheServerTookHealth(t *testing.T) {
	for _, c := range []struct {
		r      control.Reports
		daemon bool
		want   string
		level  style.Level
	}{
		{control.Reports{Health: control.HealthOK}, true, "health OK, crash reports off", style.Good},
		{control.Reports{Health: control.HealthTooOld, CrashReports: true}, true, "health not taken, the server is too old, crash reports on", style.Info},
		{control.Reports{Health: control.HealthUnreachable}, true, "health not sent, could not reach the server, crash reports off", style.Warn},
		{control.Reports{}, true, "health not sent yet, crash reports off", style.Info},
		{control.Reports{Health: control.HealthOK, CrashReports: true}, false, "health not sent, the daemon is not running, crash reports on", style.Info},
	} {
		if lv, got := Reports(c.r, c.daemon); got != c.want || lv != c.level {
			t.Errorf("Reports(%+v, %v) = %v %q, want %v %q", c.r, c.daemon, lv, got, c.level, c.want)
		}
	}
}
