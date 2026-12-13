// Command demo is the fake world the README's recordings are made in: a
// fake Bambu Lab printer on 127.0.0.1 ports 8883 and 990, and a fake
// Layerdeck server on http://127.0.0.1. The real layerdeck binary runs
// against them. sandbox.sh starts it inside a private network namespace
// with its own home folder; it refuses to start anywhere else.
//
//	demo serve SNAPSHOT          a computer that is not linked yet (for init)
//	demo serve --linked SNAPSHOT a linked computer with one printer, its
//	                             history and one print in the outbox
//
// SNAPSHOT is the printer's full report (testdata/bridge/ams2pro_pushall.json).
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/printhook"
)

const (
	token     = "demo-token-not-real"
	code      = "12345678"
	serial    = "01P00A000000001"
	printerID = "9a6cc51e-737d-40df-b80c-cf984240512e"
	server    = "http://127.0.0.1"
)

// The account's printers: Bench is the fake printer, Office answers
// nothing (init's checks fail on it), and Prusa has no driver yet. A linked
// computer's account has no Office.
const (
	bench  = `{"id":"` + printerID + `","name":"Bench","serial":"` + serial + `","local_ip":"127.0.0.1","model":"P1S","family":"bambu"}`
	office = `{"id":"5b2f6c1d-2f43-4a51-9d8e-0c1f2a3b4c5d","name":"Office","serial":"01P00A000000002","local_ip":"127.0.0.2","model":"A1","family":"bambu"}`
	prusa  = `{"id":"77aa0e9b-61c2-4f0e-8b7d-3e4f5a6b7c8d","name":"Prusa","serial":"CZPX1234X004XK12345","local_ip":"","model":"MK4","family":"prusa"}`
)

func main() {
	fs := flag.NewFlagSet("demo serve", flag.ExitOnError)
	linked := fs.Bool("linked", false, "write a linked config with one printer, its history and an outbox item")
	if len(os.Args) < 2 || os.Args[1] != "serve" {
		fmt.Fprintln(os.Stderr, "usage: demo serve [--linked] SNAPSHOT")
		os.Exit(2)
	}
	_ = fs.Parse(os.Args[2:])
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: demo serve [--linked] SNAPSHOT")
		os.Exit(2)
	}
	if err := sandboxed(); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, fs.Arg(0), *linked); err != nil {
		fmt.Fprintln(os.Stderr, "demo:", err)
		os.Exit(1)
	}
}

// sandboxed refuses to run where a real printer, the real server or a real
// config could be reached: it needs LAYERDECK_DEMO=1, the sandbox's home
// folder and a network namespace whose only interface is the loopback one.
func sandboxed() error {
	if os.Getenv("LAYERDECK_DEMO") != "1" || os.Getenv("HOME") != "/home/me" {
		return errors.New("run me through tools/demo/sandbox.sh (LAYERDECK_DEMO is not 1, or HOME is not the sandbox's)")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, i := range ifaces {
		if i.Flags&net.FlagLoopback == 0 {
			return fmt.Errorf("this network has interface %s; run me through tools/demo/sandbox.sh", i.Name)
		}
	}
	return nil
}

func serve(ctx context.Context, snapshotFile string, linked bool) error {
	snapshot, err := os.ReadFile(snapshotFile)
	if err != nil {
		return err
	}
	printer, err := bambutest.Start(serial, code)
	if err != nil {
		return err
	}
	defer printer.Close()
	printer.SetSnapshot(snapshot)
	// The printer's own ports, so every message shows 8883 and 990.
	for port, to := range map[string]string{"8883": printer.MQTTPort, "990": printer.FTPSPort} {
		if err := forward(ctx, port, to); err != nil {
			return err
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:80")
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler(linked), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	cfg := config.Config{Server: server, Site: server}
	if linked {
		sum := printer.CertificateSHA256()
		cfg.Token = token
		cfg.Printers = []config.Printer{{
			Serial: serial, PrinterID: printerID, Name: "Bench", IP: bambutest.Host, AccessCode: code,
			CertSHA256: hex.EncodeToString(sum[:]),
		}}
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	if linked {
		if err := seed(); err != nil {
			return err
		}
	}
	go printing(ctx, printer)
	fmt.Println("demo: serving; Ctrl-C to stop")
	<-ctx.Done()
	return nil
}

// seed writes yesterday's print and today's slice, which waits in the
// outbox: the server refuses prints with 503.
func seed() error {
	store := printhook.OpenStore(api.NewClient("layerdeck/demo", netx.Dial()))
	item, err := store.Put("print", "demo", http.MethodPost, "/v1/prints", map[string]any{"source": "script"}, server, "cable clips plate 1", "")
	if err != nil {
		return err
	}
	grams := 18.42
	now := time.Now().UTC()
	if err := history.Append(history.Entry{At: now.Add(-26 * time.Hour).Format(time.RFC3339), From: history.FromPrinter,
		Title: "phone stand", Printer: "Bench", Result: "completed"}); err != nil {
		return err
	}
	return history.Append(history.Entry{At: now.Add(-3 * time.Minute).Format(time.RFC3339), From: history.FromSlicer,
		Title: "cable clips plate 1", Printer: "Bambu Lab P1S", Grams: &grams, Outbox: item[strings.LastIndex(item, "/")+1:]})
}

// printing reports a job in progress every few seconds, a little further
// each time, so whoever subscribes hears it.
func printing(ctx context.Context, printer *bambutest.Printer) {
	start := time.Now()
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		pct := min(42+int(time.Since(start)/(20*time.Second)), 99)
		printer.Report([]byte(fmt.Sprintf(`{"print":{"command":"push_status","gcode_state":"RUNNING","task_id":"612345678",`+
			`"gcode_start_time":"%d","mc_percent":%d,"layer_num":%d,"total_layer_num":280,"mc_remaining_time":%d,"subtask_name":"benchy"}}`,
			start.Add(-40*time.Minute).Unix(), pct, pct*280/100, 54*(100-pct)/58)))
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// handler is the fake server. A link is approved on the third claim.
func handler(linked bool) http.Handler {
	printers := "[" + bench + "," + office + "," + prusa + "]"
	if linked {
		printers = "[" + bench + "," + prusa + "]"
	}
	var claims atomic.Int32
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/link/start":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"code":"WXYZ-2345","claim_secret":"demo-claim","verify_url":"`+server+`/link?code=WXYZ-2345"}`)
			return
		case "/v1/link/claim":
			if claims.Add(1) < 3 {
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, `{}`)
				return
			}
			_, _ = io.WriteString(w, `{"token":"`+token+`"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/bridge/events":
			events(w, r)
		case "/v1/bridge/me":
			_, _ = io.WriteString(w, `{"email":"maker@example.com","workspace":{"id":"w1","name":"Workshop"}}`)
		case "/v1/bridge/printers":
			_, _ = io.WriteString(w, printers)
		case "/v1/prints":
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, "{}")
		}
	})
}

// events is the event stream: hello, then a Test button press every six
// seconds.
func events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, "event: hello\ndata: {\"client_id\":\"c1\"}\n\n")
	flusher.Flush()
	tick := time.NewTicker(6 * time.Second)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-r.Context().Done():
			return
		case <-tick.C:
			_, _ = fmt.Fprintf(w, "event: test\ndata: {\"test_id\":\"t%d\"}\n\n", n)
			flusher.Flush()
		}
	}
}

// forward passes 127.0.0.1:port through to 127.0.0.1:to.
func forward(ctx context.Context, port, to string) error {
	ln, err := net.Listen("tcp", net.JoinHostPort(bambutest.Host, port))
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { _ = ln.Close() })
	go func() {
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			go pipe(in, net.JoinHostPort(bambutest.Host, to))
		}
	}()
	return nil
}

func pipe(in net.Conn, to string) {
	defer func() { _ = in.Close() }()
	out, err := netx.Dial()(context.Background(), "tcp", to)
	if err != nil {
		return
	}
	defer func() { _ = out.Close() }()
	var wg sync.WaitGroup
	wg.Go(func() {
		_, _ = io.Copy(out, in)
		if c, ok := out.(*net.TCPConn); ok {
			_ = c.CloseWrite()
		}
	})
	_, _ = io.Copy(in, out)
	if c, ok := in.(*net.TCPConn); ok {
		_ = c.CloseWrite()
	}
	wg.Wait()
}
