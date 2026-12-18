package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/layerdeck/bambu-mqtt/bambutest"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/setup"
)

func TestInitIsACommandWithItsHelp(t *testing.T) {
	isolate(t)
	var out, errOut bytes.Buffer
	if code := run([]string{"init", "--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "usage: layerdeck init") {
		t.Errorf("exit %d: %s%s", code, out.String(), errOut.String())
	}
	out.Reset()
	if code := run([]string{"init", "--access-code", "01P00A000000001=52918374"}, &out, &errOut); code != 2 ||
		strings.Contains(errOut.String(), "52918374") || !strings.Contains(errOut.String(), "Use --access-code-file") {
		t.Errorf("exit %d: %s", code, errOut.String())
	}
	if later["init"] || !known("init") {
		t.Error("init is still a later command")
	}
}

// In a terminal init opens the wizard; --non-interactive never does.
func TestInitInATerminalOpensTheWizard(t *testing.T) {
	isolate(t)
	oldI, oldW := interactive, runWizard
	t.Cleanup(func() { interactive, runWizard = oldI, oldW })
	interactive = func(io.Writer) bool { return true }
	opened := 0
	runWizard = func(d setup.Deps, _ bool, w setup.Waits) (bool, error) {
		opened++
		if d.Prober == nil || d.Install == nil && serviceGOOS == "linux" || w != setup.DefaultWaits {
			t.Errorf("deps %+v, waits %+v", d, w)
		}
		return true, nil
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"init"}, &out, &errOut); code != 1 || opened != 1 {
		t.Errorf("a failed apply: exit %d, opened %d", code, opened)
	}
	run([]string{"init", "--non-interactive", "--skip", "account,printers,background,slicer,updates"}, &out, &errOut)
	if opened != 1 {
		t.Errorf("--non-interactive opened the wizard")
	}
}

// A running daemon steps aside from a printer init probes, with a lease
// of its own, and follows it again when init is done.
func TestInitPausesARunningDaemonsWatcherWithALease(t *testing.T) {
	isolate(t)
	daemon := controltest.Start(t)
	release, err := pausePrinter(context.Background(), "01P00A000000001")
	if err != nil {
		t.Fatal(err)
	}
	release()
	if got := strings.Join(daemon.Steps(), ","); got != "pause 01P00A000000001 120,resume 01P00A000000001" {
		t.Errorf("steps %s", got)
	}
	// A daemon whose watcher did not stop in time still gets its lease
	// back; init goes on and says so.
	daemon.SetPauseError(errors.New("the watcher did not stop within 8 s"))
	release, err = pausePrinter(context.Background(), "01P00A000000001")
	if err == nil {
		t.Error("no error")
	}
	release()
	if got := daemon.Steps(); got[len(got)-1] != "resume 01P00A000000001" {
		t.Errorf("steps %q", got)
	}
}

// No daemon: nothing is asked.
func TestInitPausesNothingWithoutADaemon(t *testing.T) {
	isolate(t)
	release, err := pausePrinter(context.Background(), "01P00A000000001")
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// The spec's Security rule for init: its output, every view of its
// screen and its log hold neither the token nor the access code, from a
// real run against a fake server and the fake Bambu printer.
func TestInitShowsNoTokenOrAccessCode(t *testing.T) {
	const token, code = "tok-SECRET-0001", "52918374"
	const serial = "01P00A000000001"
	printer, err := bambutest.Start(serial, code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(printer.Close)
	oldDriver, oldDiscover := printerDriver, discover
	t.Cleanup(func() { printerDriver, discover = oldDriver, oldDiscover })
	printerDriver = func() driver.Driver {
		return &bambu.Driver{MQTTPort: printer.MQTTPort, FTPSPort: printer.FTPSPort, DiscoveryPort: "0"}
	}
	discover = func(context.Context, time.Duration) ([]driver.Found, error) {
		return []driver.Found{{Serial: serial, Model: "P1S", Address: printer.Host, Connection: "lan", Bound: "no"}}, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/bridge/me":
			_, _ = io.WriteString(w, `{"email":"maker@example.com","workspace":{"id":"w1","name":"Workshop"}}`)
		case "/v1/bridge/printers":
			_, _ = io.WriteString(w, `[{"id":"p1","name":"Bench","serial":"`+serial+`","local_ip":"","model":"P1S","family":"bambu"},`+
				`{"id":"p2","name":"Mk4","serial":"CZ1","model":"MK4","family":"prusa"}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	_, log := isolate(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(config.Config{Server: srv.URL, Token: token}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(file, []byte(code+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := printer.CertificateSHA256()
	sha := hex.EncodeToString(sum[:])
	outputs := map[string]string{}

	var out, errOut bytes.Buffer
	exit := run([]string{"init", "--non-interactive", "--printer", serial, "--access-code-file", serial + "=" + file,
		"--trust-cert", serial + "=" + sha, "--no-service"}, &out, &errOut)
	outputs["init --non-interactive"] = out.String() + errOut.String()
	for _, want := range []string{"maker@example.com, workspace Workshop", "ok    Certificate      trusted", "ok    Access code      accepted",
		"ok    Config           saved", "Mk4 is not followed by this client (prusa)"} {
		if !strings.Contains(outputs["init --non-interactive"], want) {
			t.Errorf("exit %d; missing %q in\n%s", exit, want, outputs["init --non-interactive"])
		}
	}
	cfg, err := config.Load()
	if err != nil || len(cfg.Printers) != 1 || cfg.Printers[0].AccessCodeFile != file || cfg.Printers[0].CertSHA256 != sha {
		t.Errorf("config %+v %v", cfg.Printers, err)
	}

	// The screen, step by step, with the code typed in.
	if err := config.Save(config.Config{Server: srv.URL, Token: token}); err != nil {
		t.Fatal(err)
	}
	var m tea.Model = setup.New(initDeps(io.Discard, io.Discard), false, setup.Waits{Every: time.Millisecond})
	views := 0
	var step func(msg tea.Msg)
	step = func(msg tea.Msg) {
		var cmd tea.Cmd
		m, cmd = m.Update(msg)
		outputs["the screen "+string(rune('a'+views%26))+strings.Repeat("'", views/26)] = m.(setup.Model).Render()
		views++
		for cmd != nil {
			next := cmd()
			cmd = nil
			switch next := next.(type) {
			case nil:
			case tea.BatchMsg:
				for _, c := range next {
					if c != nil {
						if msg := c(); msg != nil {
							step(msg)
						}
					}
				}
			default:
				step(next)
			}
		}
	}
	step(tea.WindowSizeMsg{Width: 100, Height: 50})
	step(m.Init()())
	keys := []string{"2", "enter"}
	keys = append(keys, strings.Split(code, "")...)
	keys = append(keys, "enter", "y", "esc", "3", "space", "6", "enter")
	for _, k := range keys {
		switch k {
		case "enter":
			step(tea.KeyPressMsg{Code: tea.KeyEnter})
		case "esc":
			step(tea.KeyPressMsg{Code: tea.KeyEscape})
		case "space":
			step(tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
		default:
			step(tea.KeyPressMsg{Code: rune(k[0]), Text: k})
		}
	}
	final := m.(setup.Model).Render()
	for _, want := range []string{"Config      saved", "Service     skipped"} {
		if !strings.Contains(final, want) {
			t.Errorf("missing %q in the screen:\n%s", want, final)
		}
	}
	if cfg, _ := config.Load(); len(cfg.Printers) != 1 || cfg.Printers[0].AccessCode != code {
		t.Errorf("the typed code was not saved: %+v", cfg.Printers)
	}
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the log: %v", err)
	}
	outputs["the log"] = string(logged)
	for where, text := range outputs {
		for _, secret := range []string{token, code} {
			if strings.Contains(text, secret) {
				t.Errorf("%s shows %s:\n%s", where, secret, text)
			}
		}
	}
}

func TestInitScrubsLinkTokenFromEnv(t *testing.T) {
	isolate(t)
	oldI, oldW := interactive, runWizard
	t.Cleanup(func() { interactive, runWizard = oldI, oldW })
	interactive = func(io.Writer) bool { return true }
	wantTok := "ABCD2345." + strings.Repeat("a1", 32)
	t.Setenv("LAYERDECK_LINK_TOKEN", wantTok)
	t.Setenv("LAYERDECK_SITE", "https://ld.example.org")
	var gotTok, gotSite, gotEnv string
	runWizard = func(d setup.Deps, _ bool, _ setup.Waits) (bool, error) {
		gotTok, gotSite, gotEnv = d.LinkToken, d.Site, os.Getenv("LAYERDECK_LINK_TOKEN")
		return false, nil
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"init"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errOut.String())
	}
	if gotTok != wantTok || gotSite != "https://ld.example.org" {
		t.Errorf("deps got token=%q site=%q", gotTok, gotSite)
	}
	if gotEnv != "" {
		t.Errorf("LAYERDECK_LINK_TOKEN remained in env: %q", gotEnv)
	}
}
