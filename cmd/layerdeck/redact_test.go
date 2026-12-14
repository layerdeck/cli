package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/bambu"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/watcher"
)

// The spec's Security rule: a token or an access code never appears in a
// log, in status output or on the control socket. One linked daemon that
// follows a printer (the fake Bambu printer, which takes an access code of
// the real shape, eight digits, and runs a job), every output it and the
// commands make, and both secrets looked for in each.
func TestNoOutputShowsATokenOrAnAccessCode(t *testing.T) {
	const token, code = "tok-SECRET-0001", "52918374"
	const serial = "01P00A000000001"
	const printerID = "9a6cc51e-737d-40df-b80c-cf984240512e"
	printer, err := bambutest.Start(serial, code)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(printer.Close)
	snapshot, err := os.ReadFile("../../testdata/bridge/ams2pro_pushall.json")
	if err != nil {
		t.Fatal(err)
	}
	printer.SetSnapshot(snapshot)
	oldDriver := printerDriver
	printerDriver = func() driver.Driver { return &bambu.Driver{MQTTPort: printer.MQTTPort, DiscoveryPort: "0"} }
	t.Cleanup(func() { printerDriver = oldDriver })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v1/bridge/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/printers/") { // trays, print events, progress
			_, _ = io.WriteString(w, "{}")
			return
		}
		if r.URL.Path == "/v1/bridge/me" {
			_, _ = io.WriteString(w, `{"email":"maker@example.com","workspace":{"id":"w1","name":"Workshop"}}`)
			return
		}
		if r.URL.Path == "/v1/bridge/printers" { // the account's printers: this one
			_, _ = io.WriteString(w, `[{"id":"`+printerID+`","name":"Bench","serial":"`+serial+`","local_ip":"","model":"P1S"}]`)
			return
		}
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)
	// The log of this test only: the daemon and every command append to it.
	_, log := isolate(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	sum := printer.CertificateSHA256()
	if err := config.Save(config.Config{Server: srv.URL, Token: token, Printers: []config.Printer{{
		Serial: serial, PrinterID: printerID, IP: printer.Host, AccessCode: code, CertSHA256: hex.EncodeToString(sum[:]),
	}}}); err != nil {
		t.Fatal(err)
	}
	// layerdeck printers hears the configured printer, so its listing
	// holds both the config's entry and the announcement's.
	old := discover
	discover = func(context.Context, time.Duration) ([]driver.Found, error) {
		return []driver.Found{{Serial: serial, Model: "P1S", Address: "127.0.0.1", Connection: "lan", Bound: "no"}}, nil
	}
	t.Cleanup(func() { discover = old })
	stop, stderr := daemonUp(t)
	// The daemon writes the account's printers into the config on its
	// own schedule: the printer can connect before the config names it,
	// and the screen takes the name from the config.
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := control.GetStatus(context.Background(), netx.Dial(), control.Path(), time.Second)
		printerUp := slices.ContainsFunc(st.Printers, func(p control.Part) bool {
			return p.Name == "printer/"+serial && p.State == watcher.StateConnected
		})
		cfg, _ := config.LoadReadOnly()
		named := slices.ContainsFunc(cfg.Printers, func(p config.Printer) bool { return p.Serial == serial && p.Name == "Bench" })
		if err == nil && st.Listener.State == "connected" && printerUp && named {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the listener or the printer did not connect, or the config does not name the printer: %+v, %v, %+v", st, err, cfg.Printers)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A job starts: its event goes through the outbox, its progress to the
	// server.
	printer.Report([]byte(`{"print":{"command":"push_status","gcode_state":"RUNNING","task_id":"612345678",` +
		`"gcode_start_time":"1764324000","mc_percent":12,"subtask_name":"benchy"}}`))
	// The daemon runs in this process, and each command below sets up the
	// one logger and closes it again, which leaves it on stderr, where an
	// info line is dropped: a job line logged between two commands is in
	// neither the log nor the daemon's recent lines. So the commands start
	// once the daemon has logged the job. A real daemon has a process and
	// a logger of its own.
	started := serial + ": print 612345678 started"
	for deadline := time.Now().Add(5 * time.Second); ; {
		if raw, _ := os.ReadFile(log); strings.Contains(string(raw), started) {
			break
		}
		if time.Now().After(deadline) {
			raw, _ := os.ReadFile(log)
			t.Fatalf("the daemon did not log the job within 5 s:\n%s", raw)
		}
		time.Sleep(10 * time.Millisecond)
	}

	outputs := map[string]string{}
	for _, args := range [][]string{{"status", "--json"}, {"status"}, {"doctor"}, {"printers", "--seconds", "1"}, {"printers", "--seconds", "1", "--json"},
		{"outbox"}, {"listen"}, {"logs", "-n", "1000"}} {
		var out, errOut bytes.Buffer
		run(args, &out, &errOut)
		outputs[strings.Join(args, " ")] = out.String() + errOut.String()
	}
	// The status screen, every tab and the printer's own page, from the
	// running daemon.
	for name, view := range screenViews(t) {
		outputs[name] = view
	}
	reply, err := control.Call(context.Background(), netx.Dial(), control.Path(), time.Second, control.Message{Type: "status.get"})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		t.Fatal(err)
	}
	outputs["the control socket"] = string(raw)
	stop()
	outputs["the daemon's stderr"] = stderr.String()
	logged, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the log: %v", err)
	}
	if len(logged) == 0 {
		t.Fatalf("the log %s is empty: nothing was checked in it", log)
	}
	outputs["the log"] = string(logged)

	for where, text := range outputs {
		for _, secret := range []string{token, code} {
			if strings.Contains(text, secret) {
				t.Errorf("%s shows %s:\n%s", where, secret, text)
			}
		}
	}
	if !strings.Contains(outputs["status --json"], `"token": "set"`) {
		t.Errorf("status --json does not say the token is set:\n%s", outputs["status --json"])
	}
	if !strings.Contains(outputs["doctor"], "ok    token") {
		t.Errorf("doctor did not check the token:\n%s", outputs["doctor"])
	}
	if !strings.Contains(outputs["printers --seconds 1"], "access code:    set") {
		t.Errorf("printers does not say the access code is set:\n%s", outputs["printers --seconds 1"])
	}
	if !strings.Contains(outputs["listen"], "listen stops here") {
		t.Errorf("listen did not step aside for the daemon:\n%s", outputs["listen"])
	}
	if !strings.Contains(outputs["logs -n 1000"], started) {
		t.Errorf("logs does not show the daemon's lines:\n%s", outputs["logs -n 1000"])
	}
	if !strings.Contains(outputs["the log"], "daemon") {
		t.Errorf("the log does not hold the daemon's lines:\n%s", outputs["the log"])
	}
	if !strings.Contains(outputs["doctor"], "ok    printer   printer/"+serial+": connected") {
		t.Errorf("doctor does not show the followed printer:\n%s", outputs["doctor"])
	}
	if !strings.Contains(outputs["the log"], started) {
		t.Errorf("the log does not hold the job the daemon followed:\n%s", outputs["the log"])
	}
	if !strings.Contains(outputs["the screen's printer page"], "access code set") ||
		!strings.Contains(outputs["the screen's Overview"], "Bench  connected") {
		t.Errorf("the screen does not show the followed printer:\n%s\n%s", outputs["the screen's Overview"], outputs["the screen's printer page"])
	}
	if !strings.Contains(outputs["the screen's Overview"], "maker@example.com · workspace Workshop") {
		t.Errorf("the screen does not name the account:\n%s", outputs["the screen's Overview"])
	}
	if !strings.Contains(outputs["printers --seconds 1 --json"], `"access_code": "set"`) {
		t.Errorf("printers --json does not say the access code is set:\n%s", outputs["printers --seconds 1 --json"])
	}
}

// screenViews is every tab of the status screen, as the running daemon
// and this computer's files make it, at 100 columns.
func screenViews(t *testing.T) map[string]string {
	t.Helper()
	client := api.NewClient("layerdeck/test", netx.Dial())
	store := printhook.ReadStore(client)
	d := screenDeps(status.Options{Dial: netx.Dial(), Socket: control.Path(), Store: store, Version: "test"}, store)
	var m tea.Model = screen.New(d, false)
	m, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	// Init is the look and the account's refresh, side by side: the
	// refresh first, so the look finds the account.
	batch := m.Init()().(tea.BatchMsg)
	for i := len(batch) - 1; i >= 0; i-- {
		if msg := batch[i](); msg != nil {
			m, _ = m.Update(msg)
		}
	}
	views := map[string]string{}
	for i, name := range []string{"Overview", "Printers", "History", "Outbox", "Settings"} {
		m, _ = m.Update(tea.KeyPressMsg{Code: rune('1' + i), Text: string(rune('1' + i))})
		views["the screen's "+name] = m.(screen.Model).Render()
		if name == "Printers" {
			m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			views["the screen's printer page"] = m.(screen.Model).Render()
			m, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		}
	}
	return views
}
