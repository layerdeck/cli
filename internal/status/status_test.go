package status

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/state"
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
	return Options{Dial: netx.Dial(), Socket: control.Path(), Version: "2.0.0-test",
		Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client)}
}

func ids(st control.Status) string {
	var out []string
	for _, p := range st.Problems {
		out = append(out, p.ID)
	}
	return strings.Join(out, ",")
}

func TestWithNoDaemonTheReportComesFromTheConfigAndTheOutbox(t *testing.T) {
	ownConfig(t, config.Config{Server: "https://layerdeck.example", Token: "tok"})
	o := options(t)
	for _, key := range []string{"a", "b"} {
		if _, err := o.Store.Put("print", key, http.MethodPost, "/v1/prints", map[string]any{"key": key}, "https://layerdeck.example", key, ""); err != nil {
			t.Fatal(err)
		}
	}
	st := Collect(context.Background(), o)
	if st.Daemon != control.NotRunning || st.Token != control.Set || st.Server != "https://layerdeck.example" || st.Outbox.Waiting != 2 {
		t.Errorf("status %+v", st)
	}
	if ids(st) != problem.DaemonNotRunning {
		t.Errorf("problems %q", ids(st))
	}
}

func TestARunningDaemonAnswersAndItsFoldersAreCompared(t *testing.T) {
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, RunID: "r1", Config: problem.ConfigFile(), StateDir: state.Dir(), Problems: []control.Problem{}})
	st := Collect(context.Background(), options(t))
	if st.Daemon != control.Running || st.RunID != "r1" || ids(st) != "" {
		t.Errorf("status %+v", st)
	}
	fake.SetStatus(control.Status{Daemon: control.Running, RunID: "r1", Config: filepath.Join(t.TempDir(), "other.json"), StateDir: state.Dir()})
	if st := Collect(context.Background(), options(t)); ids(st) != problem.OtherFolders {
		t.Errorf("problems %q, want other_folders", ids(st))
	}
}

func TestTheJSONNamesTheTokenOnlyAsSet(t *testing.T) {
	ownConfig(t, config.Config{Token: "tok-SECRET-0001"})
	raw, err := json.Marshal(Collect(context.Background(), options(t)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "tok-SECRET-0001") || !strings.Contains(string(raw), `"token":"set"`) {
		t.Errorf("json %s", raw)
	}
}

func TestTextShowsEveryPartAndProblem(t *testing.T) {
	st := control.Status{
		Daemon: control.Running, Version: "2.0.0-alpha.2", RunID: "0123456789abcdef", PID: 4242, StartedAt: "2026-12-03T08:00:00Z",
		Config: "/home/me/.config/layerdeck/config.v2.json", Server: "https://api.layerdeck.net", Token: control.Set,
		Listener: control.Part{Name: "listener", State: "connected", Since: "2026-12-03T08:00:01Z", LastTest: "2026-12-03T08:10:00Z"},
		Outbox:   control.OutboxStatus{Waiting: 2, Rejected: 1, NextTry: "2026-12-03T08:15:00Z", LastError: "the server is failing (the server answered 503)"},
		Printers: []control.Part{},
		Problems: []control.Problem{{ID: "outbox_full", Summary: "the outbox is full", Fix: "/opt/ld/layerdeck outbox"}},
	}
	want := "Layerdeck 2.0.0-alpha.2\n" +
		"Daemon    running since 2026-12-03T08:00:00Z (run 0123456789abcdef, pid 4242)\n" +
		"Server    https://api.layerdeck.net (token set)\n" +
		"Config    /home/me/.config/layerdeck/config.v2.json\n" +
		"Listener  connected since 2026-12-03T08:00:01Z, last Test answered 2026-12-03T08:10:00Z\n" +
		"Outbox    2 waiting, 1 rejected, next try 2026-12-03T08:15:00Z (the server is failing (the server answered 503))\n" +
		"Reports   health not sent yet, crash reports off\n" +
		"Printers  none watched\n" +
		"Problems  the outbox is full\n" +
		"            fix: /opt/ld/layerdeck outbox\n"
	if got := Text(st); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	st.Printers = []control.Part{{Name: "printer/A", State: "failed", Detail: "no answer on 8883"}}
	st.Problems = nil
	if got := Text(st); !strings.Contains(got, "Printers  printer/A: failed (no answer on 8883)\n") || !strings.Contains(got, "Problems  none\n") {
		t.Errorf("got\n%s", got)
	}
}

func TestTheJSONListsPrintersAndProblemsAsArraysNeverNull(t *testing.T) {
	ownConfig(t, config.Config{Token: "tok"})
	check := func(name string, st control.Status) {
		t.Helper()
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"printers":[`) || !strings.Contains(string(raw), `"problems":[`) {
			t.Errorf("%s: json %s, want arrays for printers and problems", name, raw)
		}
	}
	check("no daemon", Collect(context.Background(), options(t)))
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, RunID: "r1", Config: problem.ConfigFile(), StateDir: state.Dir()})
	check("a daemon that sends neither list", Collect(context.Background(), options(t)))
}

func TestOfflineChangesNothingWhenOnlyPythonsConfigIsThere(t *testing.T) {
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
	o := options(t)
	o.Store = outbox.New(state.OutboxDir(), o.Store.Client)
	st := Collect(context.Background(), o)
	if st.Daemon != control.NotRunning || st.Token != control.Set || st.Server != "https://layerdeck.example" {
		t.Errorf("status %+v", st)
	}
	for _, dir := range []string{cfgDir, base} {
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("status made %s (%v)", dir, err)
		}
	}
}

func withService(o Options, svc control.Service) Options {
	o.Service = func(context.Context) control.Service { return svc }
	o.Log = "/opt/ld/layerdeck_print.log"
	return o
}

func TestWithNoDaemonTheServiceNamesTheFix(t *testing.T) {
	ownConfig(t, config.Config{Token: "tok"})
	for _, c := range []struct {
		svc control.Service
		id  string
	}{
		{service.NoneStatus(), problem.DaemonNotRunning},
		{control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "missing"}, problem.ServiceMissing},
		{control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Path: "/u/layerdeck.service"}, problem.ServiceStopped},
	} {
		st := Collect(context.Background(), withService(options(t), c.svc))
		if ids(st) != c.id || st.Service != c.svc {
			t.Errorf("%+v: problems %q, service %+v", c.svc, ids(st), st.Service)
		}
	}
	// Without a service function, none is assumed: the fix is run.
	if st := Collect(context.Background(), options(t)); st.Service != service.NoneStatus() || ids(st) != problem.DaemonNotRunning {
		t.Errorf("no function: %+v %q", st.Service, ids(st))
	}
}

func TestARunningDaemonsReportCarriesTheService(t *testing.T) {
	ownConfig(t, config.Config{})
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Daemon: control.Running, RunID: "r1", Config: problem.ConfigFile(), StateDir: state.Dir()})
	svc := control.Service{Manager: "launchd", Unit: "app.layerdeck.layerdeck", State: "installed", Running: true}
	st := Collect(context.Background(), withService(options(t), svc))
	if st.Service != svc || ids(st) != "" {
		t.Errorf("service %+v, problems %q", st.Service, ids(st))
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"service":{"manager":"launchd","unit":"app.layerdeck.layerdeck","state":"installed","running":true}`) {
		t.Errorf("json %s", raw)
	}
}

func TestServiceText(t *testing.T) {
	for svc, want := range map[control.Service]string{
		service.NoneStatus(): "no service manager on this computer",
		{Manager: "systemd", Unit: "layerdeck.service", State: "missing"}:                  "not installed (systemd)",
		{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Running: true}: "layerdeck.service (systemd), running",
		{Manager: "systemd", Unit: "layerdeck.service", State: "managed"}:                  "layerdeck.service (systemd, managed outside Layerdeck), not running",
		{Manager: "task scheduler", Unit: "Layerdeck", State: "installed"}:                 "Layerdeck (task scheduler), not running",
	} {
		if got := ServiceText(svc); got != want {
			t.Errorf("ServiceText(%+v) = %q, want %q", svc, got, want)
		}
	}
	st := control.Status{Daemon: control.NotRunning, Service: control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "installed", Path: "/u/layerdeck.service"}}
	if got := Text(st); !strings.Contains(got, "Daemon    not running\nService   layerdeck.service (systemd), not running, /u/layerdeck.service\n") {
		t.Errorf("text:\n%s", got)
	}
}

// A daemon that runs this binary's file but reports another version runs
// the program it started from: the file was replaced under it. A daemon
// of another file, or of this version, is not.
func TestADaemonOfAReplacedBinaryIsAProblem(t *testing.T) {
	ownConfig(t, config.Config{})
	exe := filepath.Join(t.TempDir(), "layerdeck")
	if err := os.WriteFile(exe, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := controltest.Start(t)
	running := control.Status{Daemon: control.Running, RunID: "r1", Version: "2.0.0-alpha.2", Executable: exe,
		Config: problem.ConfigFile(), StateDir: state.Dir()}
	fake.SetStatus(running)
	o := options(t)
	o.Version, o.Exe = "2.0.0-alpha.4", exe
	o.Service = func(context.Context) control.Service {
		return control.Service{Manager: "systemd", Unit: "layerdeck.service", State: "managed", Running: true}
	}
	st := Collect(context.Background(), o)
	if ids(st) != problem.DaemonOutdated {
		t.Fatalf("problems %q", ids(st))
	}
	p := st.Problems[0]
	if !strings.Contains(p.Summary, "still runs layerdeck 2.0.0-alpha.2, but "+exe+" is 2.0.0-alpha.4") ||
		p.Fix != "restart it with: "+hint.Command("service", "restart") {
		t.Errorf("problem %+v", p)
	}
	o.Service = nil // started by hand
	if st := Collect(context.Background(), o); len(st.Problems) != 1 || !strings.Contains(st.Problems[0].Fix, hint.Command("run")) {
		t.Errorf("problems %+v", st.Problems)
	}
	for name, change := range map[string]func(*control.Status){
		"same version": func(s *control.Status) { s.Version = "2.0.0-alpha.4" },
		"another file": func(s *control.Status) { s.Executable = filepath.Join(t.TempDir(), "layerdeck") },
		"no file":      func(s *control.Status) { s.Executable = "" },
	} {
		s := running
		change(&s)
		fake.SetStatus(s)
		if st := Collect(context.Background(), o); ids(st) != "" {
			t.Errorf("%s: problems %q", name, ids(st))
		}
	}
}
