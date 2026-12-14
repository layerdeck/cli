package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/telemetry"
	"github.com/layerdeck/cli/internal/update"
)

const requestID = "7f1c2f0e-3b7a-4f7e-9a51-0d1d2c3b4a59"

// ownState gives the test a state folder of its own.
func ownState(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
}

func off() *bool { b := false; return &b }

// healthPosts is every health report a posted, decoded.
func healthPosts(t *testing.T, a *fakeAPI) []telemetry.Health {
	t.Helper()
	var out []telemetry.Health
	for _, raw := range a.posted(telemetry.HealthPath) {
		var h telemetry.Health
		if err := json.Unmarshal(raw, &h); err != nil {
			t.Fatal(err)
		}
		if bad := telemetry.FreeText(raw); len(bad) > 0 {
			t.Errorf("free text in a report: %v", bad)
		}
		out = append(out, h)
	}
	return out
}

// updateStates is the update states the reports gave, in order, each
// with its request id. A report the health part sent meanwhile may
// repeat a state: it is given once.
func updateStates(t *testing.T, a *fakeAPI) []string {
	t.Helper()
	var out []string
	for _, h := range healthPosts(t, a) {
		if h.Update == nil {
			continue
		}
		if s := h.Update.State + " " + h.Update.RequestID; len(out) == 0 || out[len(out)-1] != s {
			out = append(out, s)
		}
	}
	return out
}

// fakeClock is AfterFunc and Rand for a release event: it records each
// wait and runs nothing until fire.
type fakeClock struct {
	mu     sync.Mutex
	waits  []time.Duration
	fns    []func()
	asked  []int64
	random func(n int64) int64
}

func (c *fakeClock) after(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waits = append(c.waits, d)
	c.fns = append(c.fns, f)
	return func() bool { return true }
}

func (c *fakeClock) rand(n int64) int64 {
	c.mu.Lock()
	c.asked = append(c.asked, n)
	c.mu.Unlock()
	return c.random(n)
}

func (c *fakeClock) fire() {
	c.mu.Lock()
	fns := c.fns
	c.fns = nil
	c.mu.Unlock()
	for _, f := range fns {
		f()
	}
}

func TestAReleaseEventWaitsARandomTimeUpToTenMinutes(t *testing.T) {
	cfg := config.Config{AutoUpdate: on()}
	for _, c := range []struct {
		name string
		rnd  func(int64) int64
		want time.Duration
	}{
		{"the shortest", func(int64) int64 { return 0 }, 0},
		{"the longest", func(n int64) int64 { return n - 1 }, 10 * time.Minute},
		{"between", func(int64) int64 { return int64(3 * time.Minute) }, 3 * time.Minute},
	} {
		var asked int64
		got, ok := releaseDelay(cfg, "2.0.0-alpha.5", update.PreRelease, "2.0.0-alpha.6",
			func(n int64) int64 { asked = n; return c.rnd(n) })
		if !ok || got != c.want || asked != int64(ReleaseSpread)+1 {
			t.Errorf("%s: %s %v (asked for [0, %d))", c.name, got, ok, asked)
		}
	}
}

func TestAReleaseEventIsIgnoredUnlessItIsNewerOnThisChannelWithAutoUpdateOn(t *testing.T) {
	never := func(int64) int64 { t.Error("a random wait for an event that is ignored"); return 0 }
	for _, c := range []struct {
		name             string
		cfg              config.Config
		channel, version string
	}{
		{"auto_update off", config.Config{AutoUpdate: off()}, update.PreRelease, "2.0.0-alpha.6"},
		{"auto_update unset", config.Config{}, update.PreRelease, "2.0.0-alpha.6"},
		{"another channel", config.Config{AutoUpdate: on()}, update.Stable, "2.0.0"},
		{"another channel than the configured one", config.Config{AutoUpdate: on(), UpdateChannel: update.Stable}, update.PreRelease, "2.0.0-alpha.6"},
		{"an older version", config.Config{AutoUpdate: on()}, update.PreRelease, "2.0.0-alpha.4"},
		{"this version", config.Config{AutoUpdate: on()}, update.PreRelease, "2.0.0-alpha.5"},
		{"not a version", config.Config{AutoUpdate: on()}, update.PreRelease, "latest; rm -rf /"},
	} {
		if d, ok := releaseDelay(c.cfg, "2.0.0-alpha.5", c.channel, c.version, never); ok {
			t.Errorf("%s: a look in %s", c.name, d)
		}
	}
}

// A release event starts one wait; when it ends the update part looks
// with the newest version the events named as its hint.
func TestAReleaseEventMakesTheUpdatePartLookAfterItsWait(t *testing.T) {
	ownState(t)
	ownConfig(t)
	save(t, config.Config{Server: "https://api.example", AutoUpdate: on()})
	clock := &fakeClock{random: func(int64) int64 { return int64(7 * time.Minute) }}
	looks := make(chan string, 10)
	r := start(t, t.TempDir()+"/outbox", func(o *Options) {
		o.Version = "2.0.0-alpha.5"
		o.UpdateEvery = time.Hour
		o.Rand, o.AfterFunc = clock.rand, clock.after
		o.Update = func(_ context.Context, l update.LookOptions) (string, error) {
			looks <- l.Hint
			return "", nil
		}
	})
	if hint := <-looks; hint != "" {
		t.Errorf("the first look has hint %q", hint)
	}
	r.d.release(update.Stable, "2.0.0")             // another channel
	r.d.release(update.PreRelease, "2.0.0-alpha.4") // older
	r.d.release(update.PreRelease, "2.0.0-alpha.6")
	r.d.release(update.PreRelease, "2.0.0-alpha.7") // while one waits: no second wait
	clock.mu.Lock()
	waits := slices.Clone(clock.waits)
	clock.mu.Unlock()
	if !slices.Equal(waits, []time.Duration{7 * time.Minute}) {
		t.Fatalf("waits %v", waits)
	}
	select {
	case hint := <-looks:
		t.Fatalf("a look (hint %q) before the wait ended", hint)
	case <-time.After(50 * time.Millisecond):
	}
	clock.fire()
	select {
	case hint := <-looks:
		if hint != "2.0.0-alpha.7" {
			t.Errorf("hint %q", hint)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no look after the wait")
	}
}

// remoteDaemon is a linked daemon at 2.0.0-alpha.5 whose health reports
// go to a, with cfg's settings.
func remoteDaemon(t *testing.T, a *fakeAPI, cfg config.Config, remote func(context.Context, update.Step) (string, error)) (*Daemon, chan error) {
	t.Helper()
	ownState(t)
	cfg.Server, cfg.Token = a.url(), "tok"
	return runDaemon(t, func(o *Options) {
		save(t, cfg)
		o.Version = "2.0.0-alpha.5"
		o.HealthTick = time.Hour // only the report at the start and those an update sends
		o.Remote = remote
		o.Service = func(context.Context) control.Service {
			return control.Service{Manager: service.Systemd, State: service.Installed, Running: true}
		}
	})
}

// The website's Update with remote_update on (its default): the install
// runs at once, a report goes for each state under the request id, and
// the daemon restarts.
func TestAnUpdateEventInstallsReportsEachStateAndRestarts(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	d, done := remoteDaemon(t, a, config.Config{}, func(_ context.Context, step update.Step) (string, error) {
		step(update.StateChecking, "")
		step(update.StateDownloading, "2.0.0-alpha.6")
		step(update.StateInstalling, "2.0.0-alpha.6")
		return "2.0.0-alpha.6", nil
	})
	d.remoteUpdate(requestID)
	select {
	case err := <-done:
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no restart")
	}
	want := []string{"checking " + requestID, "downloading " + requestID, "installing " + requestID, "restarting " + requestID}
	if got := updateStates(t, a); !slices.Equal(got, want) {
		t.Errorf("states %q, want %q", got, want)
	}
	posts := healthPosts(t, a)
	last := posts[len(posts)-1]
	if u := last.Update; u.From != "2.0.0-alpha.5" || u.To != "2.0.0-alpha.6" || u.Reason != "" {
		t.Errorf("update %+v", u)
	}
	if s := last.Settings; s == nil || !s.RemoteUpdate || s.Service != telemetry.ServiceSystemdUser || s.ServiceManaged != telemetry.ManagedByLayerdeck ||
		s.UpdateChannel != update.PreRelease || s.AutoUpdate || !s.CrashReports {
		t.Errorf("settings %+v", s)
	}
	saved, ok := update.ReadAttempt()
	if !ok || saved.State != update.StateRestarting || saved.RequestID != requestID || saved.To != "2.0.0-alpha.6" || !saved.Remote {
		t.Errorf("saved %+v", saved)
	}
}

// With remote_update off the request is refused: nothing runs, and the
// report says why.
func TestAnUpdateEventWithRemoteUpdateOffIsRefused(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	d, done := remoteDaemon(t, a, config.Config{RemoteUpdate: off()}, func(context.Context, update.Step) (string, error) {
		t.Error("an install ran with remote_update off")
		return "", nil
	})
	d.remoteUpdate(requestID)
	eventually(t, "the refused report", func() bool { return len(updateStates(t, a)) == 1 })
	posts := healthPosts(t, a)
	u := posts[len(posts)-1].Update
	if u.State != update.StateRefused || u.Reason != update.ReasonRemoteOff || u.RequestID != requestID || u.From != "2.0.0-alpha.5" {
		t.Errorf("update %+v", u)
	}
	if s := posts[len(posts)-1].Settings; s.RemoteUpdate {
		t.Errorf("settings %+v", s)
	}
	select {
	case err := <-done:
		t.Errorf("the daemon stopped: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
}

// The install is never given anything from the event: a request id that
// is not one is ignored, and the install's only input is its own
// verified manifest (Options.Remote takes no version, address or command).
func TestAnUpdateEventGivesTheInstallNothingButItsRequestID(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	calls := make(chan struct{}, 2)
	d, _ := remoteDaemon(t, a, config.Config{}, func(_ context.Context, step update.Step) (string, error) {
		calls <- struct{}{}
		step(update.StateChecking, "")
		return "", nil // the channel's newest is this one
	})
	d.remoteUpdate("https://evil.example/layerdeck 9.9.9")
	time.Sleep(50 * time.Millisecond)
	if len(calls) != 0 || len(updateStates(t, a)) != 0 {
		t.Fatalf("a request id that is not a uuid ran an install")
	}
	d.remoteUpdate(requestID)
	eventually(t, "up_to_date", func() bool {
		s := updateStates(t, a)
		return len(s) > 0 && s[len(s)-1] == "up_to_date "+requestID
	})
	if len(calls) != 1 {
		t.Errorf("%d installs", len(calls))
	}
}

// The daemon started again after the update reports it done in its first
// report, under the same request id.
func TestTheRestartedDaemonsFirstReportSaysDone(t *testing.T) {
	a := newAPI(t, "tok")
	a.takeReports = true
	ownState(t)
	at := time.Date(2026, 12, 14, 16, 2, 0, 0, time.UTC)
	if err := update.WriteAttempt(update.Attempt{RequestID: requestID, Remote: true, State: update.StateRestarting,
		From: "2.0.0-alpha.4", To: "2.0.0-alpha.5", StartedAt: at, At: at}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Server: a.url(), Token: "tok"}
	runDaemon(t, func(o *Options) {
		save(t, cfg)
		o.Version = "2.0.0-alpha.5"
		o.HealthTick = time.Hour
	})
	eventually(t, "the first report", func() bool { return len(a.posted(telemetry.HealthPath)) >= 1 })
	first := healthPosts(t, a)[0]
	if u := first.Update; u == nil || u.State != update.StateDone || u.RequestID != requestID || u.To != "2.0.0-alpha.5" || u.From != "2.0.0-alpha.4" {
		t.Errorf("first report's update %+v", first.Update)
	}
	if saved, _ := update.ReadAttempt(); saved.State != update.StateDone {
		t.Errorf("saved %+v", saved)
	}
}

func TestTheServiceKindIsAllowListed(t *testing.T) {
	for _, c := range []struct {
		svc           control.Service
		known         bool
		runner        string
		kind, managed string
	}{
		{control.Service{Manager: service.Systemd, State: service.Installed}, true, "service", telemetry.ServiceSystemdUser, telemetry.ManagedByLayerdeck},
		{control.Service{Manager: service.Systemd, State: service.Managed}, true, "service", telemetry.ServiceSystemdUser, telemetry.ManagedOutside},
		{control.Service{Manager: service.Launchd, State: service.Installed}, true, "service", telemetry.ServiceLaunchd, telemetry.ManagedByLayerdeck},
		{control.Service{Manager: service.TaskScheduler, State: service.Installed}, true, "background", telemetry.ServiceSchtasks, telemetry.ManagedByLayerdeck},
		{control.Service{Manager: service.Systemd, State: service.Missing}, true, "terminal", telemetry.ServiceNone, ""},
		{control.Service{Manager: service.Systemd, State: service.Missing}, true, "service", telemetry.ServiceOther, telemetry.ManagedOutside},
		{control.Service{Manager: service.None, State: service.Missing}, true, "background", telemetry.ServiceNone, ""},
		{control.Service{}, false, "terminal", telemetry.ServiceNone, ""},
	} {
		kind, managed := serviceKind(c.svc, c.known, c.runner)
		if kind != c.kind || managed != c.managed {
			t.Errorf("%+v %s: %s %s, want %s %s", c.svc, c.runner, kind, managed, c.kind, c.managed)
		}
	}
}
