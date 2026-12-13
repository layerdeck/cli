package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// The spec's Security rule: a token or an access code never appears in a
// log, in status output or on the control socket. One linked daemon,
// every output it and the commands make, and both secrets looked for in
// each.
func TestNoOutputShowsATokenOrAnAccessCode(t *testing.T) {
	const token, code = "tok-SECRET-0001", "code-SECRET-0002"
	const serial = "01P00A000000001"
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
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(srv.Close)
	// The log of this test only: the daemon and every command append to it.
	_, log := isolate(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(config.Config{Server: srv.URL, Token: token,
		Printers: []config.Printer{{Serial: serial, AccessCode: code}}}); err != nil {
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
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := control.GetStatus(context.Background(), netx.Dial(), control.Path(), time.Second)
		if err == nil && st.Listener.State == "connected" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the listener did not connect: %+v, %v", st, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	outputs := map[string]string{}
	for _, args := range [][]string{{"status", "--json"}, {"status"}, {"doctor"}, {"printers", "--seconds", "1"}, {"printers", "--seconds", "1", "--json"},
		{"outbox"}, {"listen"}} {
		var out, errOut bytes.Buffer
		run(args, &out, &errOut)
		outputs[strings.Join(args, " ")] = out.String() + errOut.String()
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
	if !strings.Contains(outputs["the log"], "daemon") {
		t.Errorf("the log does not hold the daemon's lines:\n%s", outputs["the log"])
	}
	if !strings.Contains(outputs["printers --seconds 1 --json"], `"access_code": "set"`) {
		t.Errorf("printers --json does not say the access code is set:\n%s", outputs["printers --seconds 1 --json"])
	}
}
