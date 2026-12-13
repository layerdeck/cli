package watcher

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/daemon"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printer/bambu"
)

func TestTheSetFollowsPrintersWithAnID(t *testing.T) {
	set := &Set{Driver: newFakeDriver()}
	cfg := config.Config{Printers: []config.Printer{
		{Serial: "01P00A000000001", PrinterID: printerID},
		{Serial: "01P00A000000002"},                       // not on the account yet
		{Serial: "SN; rm -rf ~", PrinterID: "x"},          // not a serial
		{Serial: "01P00A000000001", PrinterID: printerID}, // listed twice
	}}
	workers := set.Workers(cfg)
	if len(workers) != 1 || workers[0].Name() != "printer/01P00A000000001" {
		t.Fatalf("workers = %v", workers)
	}
}

// "enabled": false turns a printer's watcher off; true or no key leaves it
// on.
func TestAPrinterTurnedOffIsNotFollowed(t *testing.T) {
	off, on := false, true
	cfg := config.Config{Printers: []config.Printer{
		{Serial: "01P00A000000001", PrinterID: printerID, Enabled: &off},
		{Serial: "01P00A000000002", PrinterID: "p2", Enabled: &on},
		{Serial: "01P00A000000003", PrinterID: "p3"},
	}}
	workers := (&Set{Driver: newFakeDriver()}).Workers(cfg)
	if len(workers) != 2 || workers[0].Name() != "printer/01P00A000000002" || workers[1].Name() != "printer/01P00A000000003" {
		t.Fatalf("workers = %v", workers)
	}
}

// The daemon's supervisor runs a real Bambu watcher against the fake
// printer until it reports connected.
func TestTheSupervisorRunsABambuWatcher(t *testing.T) {
	printer := bambutest.New(t)
	data, err := os.ReadFile("../../testdata/bridge/ams2pro_pushall.json")
	if err != nil {
		t.Fatal(err)
	}
	printer.SetSnapshot(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	t.Cleanup(srv.Close)
	client := api.NewClient("layerdeck/test", netx.Dial())
	sum := printer.CertificateSHA256()
	set := &Set{
		Driver: &bambu.Driver{MQTTPort: printer.MQTTPort},
		Deps: Deps{
			Client: client, Store: outbox.New(filepath.Join(t.TempDir(), "outbox"), client),
			Settings: func() (string, string) { return srv.URL, "tok" }, Host: "bench", Instance: NewInstance(),
		},
	}
	cfg := config.Config{Printers: []config.Printer{{
		Serial: printer.Serial, PrinterID: printerID, IP: printer.Host, AccessCode: printer.AccessCode,
		CertSHA256: hex.EncodeToString(sum[:]),
	}}}
	sup := daemon.NewSupervisor(10*time.Millisecond, time.Second)
	defer sup.Stop()
	sup.Reconcile(context.Background(), set.Workers(cfg))
	eventually(t, "a connected printer", func() bool {
		for _, p := range sup.States() {
			if p.Name == "printer/"+printer.Serial && p.State == StateConnected {
				return true
			}
		}
		return false
	})
}

// A serial listed twice is followed by its first entry only: when that one
// is off, the second is not followed either.
func TestASerialListedTwiceFollowsItsFirstEntry(t *testing.T) {
	off := false
	cfg := config.Config{Printers: []config.Printer{
		{Serial: "01P00A000000001", PrinterID: printerID, Enabled: &off},
		{Serial: "01P00A000000001", PrinterID: printerID},
	}}
	if workers := (&Set{Driver: newFakeDriver()}).Workers(cfg); len(workers) != 0 {
		t.Fatalf("workers = %v", workers)
	}
}
