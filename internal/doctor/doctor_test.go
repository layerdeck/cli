package doctor

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
)

func ownConfig(t *testing.T, cfg config.Config) {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
}

func options(t *testing.T) Options {
	t.Helper()
	client := api.NewClient("layerdeck/test", netx.Dial())
	return Options{Client: client, Dial: netx.Dial(), Socket: control.Path(),
		Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client)}
}

// find is the first check of that name and level, or of that name when
// level is "".
func find(checks []Check, name string, level Level) (Check, bool) {
	for _, c := range checks {
		if c.Name == name && (level == "" || c.Level == level) {
			return c, true
		}
	}
	return Check{}, false
}

// server answers GET /v1/bridge/printers: 200 for the good token, else 401.
type server struct {
	url  string
	mu   sync.Mutex
	seen []string
}

func newServer(t *testing.T, good string) *server {
	t.Helper()
	s := &server{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.seen = append(s.seen, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer "+good {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *server) requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

func TestDoctorOnAComputerNotLinkedYet(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	ownConfig(t, config.Config{})
	checks := Run(context.Background(), options(t))
	if c, ok := find(checks, "link", Fail); !ok || c.Fix != "/opt/ld/layerdeck link" {
		t.Errorf("link %+v", c)
	}
	if _, ok := find(checks, "token", Note); !ok {
		t.Errorf("the token was checked without a token: %+v", checks)
	}
	if c, ok := find(checks, "daemon", Warn); !ok || c.Fix != "/opt/ld/layerdeck run" {
		t.Errorf("daemon %+v", c)
	}
	var out bytes.Buffer
	if code := Print(&out, checks); code != 1 {
		t.Errorf("exit %d, want 1", code)
	}
}

func TestDoctorAsksTheServerAboutTheToken(t *testing.T) {
	srv := newServer(t, "good")
	ownConfig(t, config.Config{Server: srv.url, Token: "good"})
	if c, ok := find(Run(context.Background(), options(t)), "token", ""); !ok || c.Level != OK {
		t.Errorf("token %+v", c)
	}
	if got := srv.requests(); len(got) != 1 || got[0] != "GET /v1/bridge/printers" {
		t.Errorf("requests %v", got)
	}
	ownConfig(t, config.Config{Server: srv.url, Token: "revoked"})
	c, _ := find(Run(context.Background(), options(t)), "token", "")
	if c.Level != Fail || !strings.Contains(c.Fix, "link") {
		t.Errorf("a revoked token: %+v", c)
	}
}

func TestDoctorOfflineAsksNothing(t *testing.T) {
	srv := newServer(t, "good")
	ownConfig(t, config.Config{Server: srv.url, Token: "good"})
	o := options(t)
	o.Offline = true
	if c, _ := find(Run(context.Background(), o), "token", ""); c.Level != Note {
		t.Errorf("token %+v", c)
	}
	if got := srv.requests(); len(got) != 0 {
		t.Errorf("requests %v", got)
	}
}

func TestDoctorReadsTheRunningDaemon(t *testing.T) {
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	mine := control.Status{Daemon: control.Running, RunID: "r1", Version: "2.0.0", StartedAt: "2026-12-03T08:00:00Z",
		Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected}}
	fake.SetStatus(mine)
	checks := Run(context.Background(), options(t))
	if _, ok := find(checks, "daemon", OK); !ok {
		t.Errorf("daemon: %+v", checks)
	}
	if _, ok := find(checks, "listener", OK); !ok {
		t.Errorf("listener: %+v", checks)
	}

	other := mine
	other.Config = filepath.Join(t.TempDir(), "other.json")
	other.Listener.State, other.Listener.Detail = listen.StateRetrying, "event stream lost"
	fake.SetStatus(other)
	checks = Run(context.Background(), options(t))
	if c, ok := find(checks, "daemon", Fail); !ok || !strings.Contains(c.Detail, "other.json") {
		t.Errorf("another config: %+v", checks)
	}
	if c, ok := find(checks, "listener", Warn); !ok || !strings.Contains(c.Detail, "event stream lost") {
		t.Errorf("listener: %+v", c)
	}
}

func TestPrintPutsTheFixUnderItsCheck(t *testing.T) {
	var out bytes.Buffer
	code := Print(&out, []Check{
		{Name: "config", Level: OK, Detail: "/c/config.v2.json"},
		{Name: "link", Level: Fail, Detail: "this computer is not linked", Fix: "/opt/ld/layerdeck link"},
	})
	want := "ok    config    /c/config.v2.json\n" +
		"fail  link      this computer is not linked\n" +
		"                fix: /opt/ld/layerdeck link\n"
	if out.String() != want || code != 1 {
		t.Errorf("exit %d, got\n%s\nwant\n%s", code, out.String(), want)
	}
}

func TestATerminalGetsMarksAndATally(t *testing.T) {
	checks := []Check{
		{Name: "config", Level: OK, Detail: "/c/config.v2.json"},
		{Name: "token", Level: Note, Detail: "not checked (--offline)"},
		{Name: "daemon", Level: Warn, Detail: "no daemon", Fix: "/opt/ld/layerdeck run"},
		{Name: "link", Level: Fail, Detail: "this computer is not linked", Fix: "/opt/ld/layerdeck link"},
	}
	var out bytes.Buffer
	code := PrintStyled(&out, checks, style.Terminal(false))
	want := "✓ config    /c/config.v2.json\n" +
		"i token     not checked (--offline)\n" +
		"! daemon    no daemon\n" +
		"            fix /opt/ld/layerdeck run\n" +
		"✗ link      this computer is not linked\n" +
		"            fix /opt/ld/layerdeck link\n" +
		"\n✗ 1 failure, 1 warning of 4 checks\n"
	if out.String() != want || code != 1 {
		t.Errorf("exit %d, got\n%s\nwant\n%s", code, out.String(), want)
	}
	out.Reset()
	if code := PrintStyled(&out, checks[:2], style.Terminal(false)); code != 0 || !strings.HasSuffix(out.String(), "\n✓ All 2 checks passed\n") {
		t.Errorf("exit %d, got\n%s", code, out.String())
	}
}

func TestDoctorShowsAPrintersDetailAsIs(t *testing.T) {
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	refused := "the printer refused the access code; type the one on its screen with: layerdeck printers"
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected},
		Printers: []control.Part{
			{Name: "X1C", State: "connected"},
			{Name: "P1S", State: "access_refused", Detail: refused},
		}})
	checks := Run(context.Background(), options(t))
	if c, ok := find(checks, "printer", OK); !ok || c.Detail != "X1C: connected" {
		t.Errorf("a connected printer: %+v", checks)
	}
	if c, ok := find(checks, "printer", Warn); !ok || c.Detail != "P1S: access_refused ("+refused+")" {
		t.Errorf("a refused printer: %+v", checks)
	}
}

func TestDoctorNamesAFixForALostEventStream(t *testing.T) {
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateRetrying, Detail: "event stream lost (EOF); reconnecting in 5 s"}})
	if c, ok := find(Run(context.Background(), options(t)), "listener", Warn); !ok || !strings.Contains(c.Fix, "network") {
		t.Errorf("listener %+v", c)
	}
}

// brokenState points the state folder into a fresh base folder, for each
// platform's variable, and returns the state folder. The config's warning
// about the pending link it cannot read there is not this test's.
func brokenState(t *testing.T) string {
	t.Helper()
	t.Cleanup(logx.SetOutput(io.Discard))
	base := filepath.Join(t.TempDir(), "base")
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("HOME", base)
	t.Setenv("LOCALAPPDATA", base)
	return state.Dir()
}

func TestDoctorNamesAFixForAFolderItCannotUse(t *testing.T) {
	ownConfig(t, config.Config{})
	dir := brokenState(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, ok := find(Run(context.Background(), options(t)), "folders", Fail)
	if !ok || !strings.Contains(c.Detail, "is not a folder") || !strings.Contains(c.Detail, "remove it or fix it") {
		t.Errorf("a file for a folder: %+v", c)
	}
	if c.Fix != "" {
		t.Errorf("the detail names the fix, so Fix repeats it: %q", c.Fix)
	}
}

func TestDoctorNamesAFixWhenAFolderCannotBeLookedAt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports a path under a file as missing, which CheckDir accepts")
	}
	ownConfig(t, config.Config{})
	dir := brokenState(t)
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(filepath.Dir(parent), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parent, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, ok := find(Run(context.Background(), options(t)), "folders", Fail)
	if !ok || !strings.Contains(c.Fix, dir) {
		t.Errorf("a folder under a file: %+v", c)
	}
}

// pythonOnly leaves only Python's config.json: no config.v2.json, and no
// config or state folder yet. It returns the Python file and the folders
// doctor must not make.
func pythonOnly(t *testing.T) (string, []string) {
	t.Helper()
	cfgDir := filepath.Join(t.TempDir(), "config")
	t.Cleanup(config.SetPath(filepath.Join(cfgDir, config.FileName)))
	py := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(py, []byte(`{"token":"py_token","server":"https://layerdeck.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAYERDECK_CONFIG", py)
	base := filepath.Join(t.TempDir(), "base")
	t.Setenv("XDG_STATE_HOME", base)
	t.Setenv("HOME", base)
	t.Setenv("LOCALAPPDATA", base)
	return py, []string{cfgDir, base}
}

func TestDoctorChangesNothingWhenOnlyPythonsConfigIsThere(t *testing.T) {
	py, folders := pythonOnly(t)
	client := api.NewClient("layerdeck/test", netx.Dial())
	o := Options{Client: client, Dial: netx.Dial(), Socket: control.Path(), Store: outbox.New(state.OutboxDir(), client), Offline: true}
	checks := Run(context.Background(), o)
	for _, dir := range folders {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("doctor made %s (%v)", dir, err)
		}
	}
	if c, ok := find(checks, "config", OK); !ok || !strings.Contains(c.Detail, "would import "+py) {
		t.Errorf("config %+v", c)
	}
	if _, ok := find(checks, "link", OK); !ok {
		t.Errorf("the imported token is not seen: %+v", checks)
	}
}

func TestDoctorShowsAConnectingPrinterAsANote(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected},
		Printers: []control.Part{
			{Name: "X1C", State: "connecting", Detail: "192.168.1.50"},
			{Name: "P1S"},
		}})
	checks := Run(context.Background(), options(t))
	if c, ok := find(checks, "printer", Note); !ok || c.Detail != "X1C: connecting (192.168.1.50)" {
		t.Errorf("a connecting printer: %+v", checks)
	}
	c, ok := find(checks, "printer", Warn)
	if !ok || !strings.Contains(c.Detail, "P1S") || !strings.Contains(c.Detail, "unknown") || c.Fix != "wait a few seconds and check again with: /opt/ld/layerdeck doctor" {
		t.Errorf("a printer with no state: %+v", checks)
	}
}

func TestListenerFixWhileConnecting(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	if got := listenerFix(listen.StateConnecting); got != "wait a few seconds and check again with: /opt/ld/layerdeck doctor" {
		t.Errorf("connecting: %q", got)
	}
	if got := listenerFix(listen.StateTokenRejected); got != "" {
		t.Errorf("token_rejected's detail names its fix: %q", got)
	}
}

func TestDoctorReportsAServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	ownConfig(t, config.Config{Server: srv.URL, Token: "secret_token_value"})
	c, _ := find(Run(context.Background(), options(t)), "token", "")
	if c.Level != Warn || !strings.Contains(c.Detail, "503") || c.Fix == "" || strings.Contains(c.Detail+c.Fix, "secret_token_value") {
		t.Errorf("a 503: %+v", c)
	}
}

func TestDoctorReportsAServerItCannotReachWithoutTheToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	ownConfig(t, config.Config{Server: url, Token: "secret_token_value"})
	c, _ := find(Run(context.Background(), options(t)), "token", "")
	if c.Level != Warn || !strings.Contains(c.Detail, "could not be reached") || !strings.Contains(c.Fix, "network") {
		t.Errorf("an unreachable server: %+v", c)
	}
	if strings.Contains(c.Detail+c.Fix, "secret_token_value") {
		t.Errorf("the token is shown: %+v", c)
	}
}

// The daemon's own problems show as failures with their fix: a paused
// token while the server, asked now, accepts it again, say. Those doctor
// finds itself from the same config are not shown twice.
func TestDoctorShowsTheDaemonsOwnProblems(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	ownConfig(t, config.Config{Token: "tok"})
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected},
		Problems: []control.Problem{problem.Rejected(), problem.Unlinked()}})
	o := options(t)
	o.Offline = true
	checks := Run(context.Background(), o)
	c, ok := find(checks, "daemon", Fail)
	if !ok || c.Detail != problem.Rejected().Summary || c.Fix != "/opt/ld/layerdeck link" {
		t.Errorf("the paused token: %+v", checks)
	}
	if Print(io.Discard, checks) != 1 {
		t.Error("doctor passed with the daemon paused")
	}
	for _, c := range checks {
		if c.Name == "daemon" && c.Detail == problem.Unlinked().Summary {
			t.Errorf("a problem doctor checks itself shown again: %+v", c)
		}
	}
}

// A printer in one of the supervisor's states gets a fix: failed names its
// error in the detail and is retried, starting and paused pass like
// connecting, and stopped says why and what to do.
func TestDoctorNamesAFixForAPrintersSupervisorState(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	failed := "the printer connection was lost: EOF; starting it again in 2s"
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected},
		Printers: []control.Part{
			{Name: "printer/A", State: daemon.StateFailed, Detail: failed},
			{Name: "printer/B", State: daemon.StateStarting},
			{Name: "printer/C", State: daemon.StateStopped},
			{Name: "printer/D", State: daemon.StatePaused, Detail: daemon.PausedDetail},
		}})
	byName := map[string]Check{}
	for _, c := range Run(context.Background(), options(t)) {
		if c.Name == "printer" {
			byName[strings.SplitN(c.Detail, ":", 2)[0]] = c
		}
	}
	want := map[string]Check{
		"printer/A": {Name: "printer", Level: Warn, Detail: "printer/A: failed (" + failed + ")",
			Fix: "it is retried automatically. If it keeps failing, check that the printer is on and reachable from this computer, " +
				"then check again with: /opt/ld/layerdeck doctor"},
		"printer/B": {Name: "printer", Level: Note, Detail: "printer/B: starting"},
		"printer/C": {Name: "printer", Level: Warn, Detail: "printer/C: stopped",
			Fix: "the daemon stops a part only for a moment, while it shuts down or applies a changed config, so " +
				"wait a few seconds and check again with: /opt/ld/layerdeck doctor. " +
				"If it stays stopped, start the daemon again with: /opt/ld/layerdeck run"},
		"printer/D": {Name: "printer", Level: Note, Detail: "printer/D: paused (layerdeck ams is using the printer)"},
	}
	for name, w := range want {
		if got := byName[name]; got != w {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, w)
		}
	}
}

// Every listener state that is not connected gets a fix, from the
// listener's own states or the supervisor's, unless its detail is a
// problem's sentence that names one.
func TestDoctorNamesAFixForEachListenerState(t *testing.T) {
	defer hint.SetProgram("/opt/ld/layerdeck")()
	ownConfig(t, config.Config{})
	for part, want := range map[string]string{
		listen.StateRetrying:      "check this computer's network",
		listen.StateConnecting:    "wait a few seconds and check again with: /opt/ld/layerdeck doctor",
		listen.StateConfigError:   "once what it names is fixed, the daemon reads the config again within seconds. Then check again with: /opt/ld/layerdeck doctor",
		listen.StateServerInvalid: "set an https address as server in " + problem.ConfigFile(),
		daemon.StateStarting:      "wait a few seconds and check again with: /opt/ld/layerdeck doctor",
		daemon.StateFailed:        "it is retried automatically. If it keeps failing, check this computer's network, then check again with: /opt/ld/layerdeck doctor",
		daemon.StateStopped:       "If it stays stopped, start the daemon again with: /opt/ld/layerdeck run",
	} {
		t.Run(part, func(t *testing.T) {
			fake := controltest.Start(t)
			fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
				Listener: control.Part{Name: "listener", State: part, Detail: "what it says"}})
			c, ok := find(Run(context.Background(), options(t)), "listener", Warn)
			if !ok || !strings.Contains(c.Fix, want) || c.Detail != part+": what it says" {
				t.Errorf("%+v, want a fix with %q", c, want)
			}
		})
	}
	for _, part := range []string{listen.StateNotLinked, listen.StateTokenRejected} {
		if got := listenerFix(part); got != "" {
			t.Errorf("%s's detail names its fix: %q", part, got)
		}
	}
}

func TestDoctorChecksTheServiceAndTakesTheDaemonsFixFromIt(t *testing.T) {
	ownConfig(t, config.Config{})
	o := options(t)
	o.Log = "/opt/ld/layerdeck_print.log"
	set := func(svc control.Service) { o.Service = func(context.Context) control.Service { return svc } }

	set(control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "missing"})
	checks := Run(context.Background(), o)
	if c, ok := find(checks, "service", Note); !ok || c.Fix != "" || !strings.Contains(c.Detail, "not installed") {
		t.Errorf("missing: %+v", checks)
	}
	if c, ok := find(checks, "daemon", Warn); !ok || c.Fix != hint.Command("service", "install") {
		t.Errorf("daemon: %+v", c)
	}

	set(control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Path: "/u/layerdeck.service"})
	checks = Run(context.Background(), o)
	if c, ok := find(checks, "service", Warn); !ok || c.Detail != "layerdeck.service (systemd), not running, /u/layerdeck.service" {
		t.Errorf("stopped: %+v", checks)
	}
	if c, ok := find(checks, "daemon", Warn); !ok || !strings.Contains(c.Fix, hint.Command("service", "restart")) || !strings.Contains(c.Fix, "see why in /opt/ld/layerdeck_print.log") {
		t.Errorf("daemon: %+v", c)
	}

	set(service.NoneStatus())
	checks = Run(context.Background(), o)
	if _, ok := find(checks, "service", Note); !ok {
		t.Errorf("none: %+v", checks)
	}
	if c, ok := find(checks, "daemon", Warn); !ok || c.Fix != hint.Command("run") {
		t.Errorf("daemon: %+v", c)
	}

	// A daemon started by hand, with no service: install is the fix.
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, Config: problem.ConfigFile(), StateDir: state.Dir(),
		Listener: control.Part{Name: "listener", State: listen.StateConnected}})
	set(control.Service{Manager: "launchd", Unit: "app.layerdeck.layerdeck", State: "missing"})
	checks = Run(context.Background(), o)
	if c, ok := find(checks, "service", Note); !ok || c.Fix != "run it in the background with: "+hint.Command("service", "install") {
		t.Errorf("by hand: %+v", checks)
	}
	set(control.Service{Manager: "launchd", Unit: "app.layerdeck.layerdeck", State: "managed", Running: true, Path: "/p.plist"})
	checks = Run(context.Background(), o)
	if c, ok := find(checks, "service", OK); !ok || c.Detail != "app.layerdeck.layerdeck (launchd, managed outside Layerdeck), running, /p.plist" {
		t.Errorf("running: %+v", checks)
	}
	for _, c := range checks {
		if c.Name == "service" && c.Level != OK {
			t.Errorf("a second service check: %+v", c)
		}
	}
}

// Doctor shows the Updates lines of status: with --offline from the last
// saved look, asking nothing; a newer release is a note, not a warning.
func TestDoctorShowsEachChannelsNewestRelease(t *testing.T) {
	ownConfig(t, config.Config{Site: "https://www.layerdeck.net"})
	at := time.Now().UTC().Format(time.RFC3339)
	if err := update.WriteLooks(update.Looks{Site: "https://www.layerdeck.net", Channels: []control.ChannelRelease{
		{Channel: update.PreRelease, Latest: "2.0.0-alpha.3", CheckedAt: at, TriedAt: at},
		{Channel: update.Stable, None: true, CheckedAt: at, TriedAt: at},
	}}); err != nil {
		t.Fatal(err)
	}
	o := options(t)
	o.Offline, o.Version = true, "2.0.0-alpha.2"
	var got []string
	for _, c := range Run(context.Background(), o) {
		if c.Name == "updates" {
			got = append(got, string(c.Level)+" "+c.Detail)
		}
	}
	want := []string{"ok auto-update off, pre-release channel",
		"note pre-release  2.0.0-alpha.3 available, run " + hint.Command("update"),
		"ok stable       none published yet"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Doctor fails a daemon that still runs the program this binary's file
// held before it was replaced, with the fix.
func TestDoctorFailsADaemonOfAReplacedBinary(t *testing.T) {
	ownConfig(t, config.Config{})
	exe := filepath.Join(t.TempDir(), "layerdeck")
	if err := os.WriteFile(exe, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, RunID: "r1", Version: "2.0.0-alpha.2", Executable: exe,
		Config: problem.ConfigFile(), StateDir: state.Dir(), Listener: control.Part{Name: "listener", State: listen.StateConnected}})
	o := options(t)
	o.Version, o.Exe = "2.0.0-alpha.4", exe
	o.Service = func(context.Context) control.Service {
		return control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "managed", Running: true}
	}
	c, ok := find(Run(context.Background(), o), "daemon", Fail)
	if !ok || !strings.Contains(c.Detail, "still runs layerdeck 2.0.0-alpha.2") || c.Fix != "restart it with: "+hint.Command("service", "restart") {
		t.Errorf("daemon check %+v", c)
	}
	o.Version = "2.0.0-alpha.2"
	if c, ok := find(Run(context.Background(), o), "daemon", Fail); ok {
		t.Errorf("the same version failed: %+v", c)
	}
}
