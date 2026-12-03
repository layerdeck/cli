package main

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/bambu-mqtt/bambutest"
)

// A full status report: an AMS 2 Pro with four trays (one empty), the
// external spool, and the IP as an integer, as ha-bambulab shows them.
const statusReport = `{"print":{"command":"push_status","gcode_state":"IDLE","mc_percent":0,` +
	`"layer_num":0,"total_layer_num":0,"task_id":"0","subtask_name":"",` +
	`"ams":{"tray_exist_bits":"d","tray_now":"255","ams":[{"id":"0","tray":[` +
	`{"id":"0","tray_type":"PLA","tag_uid":"A1B2C3D4E5F60718"},{"id":"1","state":3},` +
	`{"id":"2","tray_type":"PETG"},{"id":"3","tray_type":"PLA"}]}]},` +
	`"vt_tray":{"id":"254","tray_type":""},"net":{"info":[{"ip":3232235826}]}}}`

func versionReply(serial string) string {
	return `{"info":{"command":"get_version","sequence_id":"1","module":[` +
		`{"name":"ota","sw_ver":"01.01.00.00","sn":"` + serial + `","product_name":"Bambu Lab P2S"},` +
		`{"name":"n3f/0","sw_ver":"00.00.06.40","sn":"19C06A123400042"}]}}`
}

// answerVersion answers get_version as a printer does, and afterwards
// sends the deltas given, until the test ends.
func answerVersion(t *testing.T, p *bambutest.Printer, deltas ...string) {
	t.Helper()
	ctx := t.Context()
	go func() {
		for {
			select {
			case req := <-p.Requests():
				if strings.Contains(string(req), `"get_version"`) {
					p.Report([]byte(versionReply(p.Serial)))
					for _, d := range deltas {
						p.Report([]byte(d))
					}
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func fakeTarget(p *bambutest.Printer) target {
	return target{
		Host: p.Host, Serial: p.Serial, AccessCode: p.AccessCode,
		MQTTPort: p.MQTTPort, FTPSPort: p.FTPSPort,
		Dialer: netDialer{}, Timeout: 5 * time.Second,
	}
}

func byID(checks []check) map[string]check {
	m := make(map[string]check, len(checks))
	for _, c := range checks {
		m[c.ID] = c
	}
	return m
}

func wantStatus(t *testing.T, checks map[string]check, id string, want status) {
	t.Helper()
	c, ok := checks[id]
	if !ok {
		t.Fatalf("no %s check", id)
	}
	if c.Status != want {
		t.Fatalf("%s = %s (%s), want %s", id, c.Status, c.Detail, want)
	}
}

func TestMQTTChecksPassAgainstAPrinterThatAnswers(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)

	res := runMQTT(t.Context(), fakeTarget(p), &recorder{})
	got := byID(res.checks)
	for _, id := range []string{"mqtt.tls", "mqtt.login", "mqtt.status", "mqtt.get_version"} {
		wantStatus(t, got, id, pass)
		if !got[id].Gate {
			t.Errorf("%s should be a gate check", id)
		}
	}
	if res.status == nil || res.version == nil {
		t.Fatal("the status report and the get_version reply should be kept")
	}
	if d := got["mqtt.fields"].Detail; !strings.Contains(d, "gcode_state") || !strings.Contains(d, "missing:") {
		t.Errorf("mqtt.fields = %q", d)
	}
	if d := got["mqtt.slots"].Detail; !strings.Contains(d, "vt_tray id 254") || !strings.Contains(d, "trays 0,1,2,3") {
		t.Errorf("mqtt.slots = %q", d)
	}
	if d := got["mqtt.get_version"].Detail; !strings.Contains(d, "Bambu Lab P2S") || !strings.Contains(d, "n3f/0") {
		t.Errorf("mqtt.get_version = %q", d)
	}
	wantStatus(t, got, "mqtt.ams_full", info)
	if !strings.Contains(got["mqtt.ams_full"].Detail, "is a full AMS report") {
		t.Errorf("mqtt.ams_full = %q", got["mqtt.ams_full"].Detail)
	}
}

func TestAWrongAccessCodeFailsTheLoginButNotTheHandshake(t *testing.T) {
	p := bambutest.New(t)
	tg := fakeTarget(p)
	tg.AccessCode = "00000000"
	got := byID(runMQTT(t.Context(), tg, &recorder{}).checks)
	wantStatus(t, got, "mqtt.tls", pass)
	wantStatus(t, got, "mqtt.login", fail)
}

func TestThePinIsChecked(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	sum := p.CertificateSHA256()

	tg := fakeTarget(p)
	tg.Pin = hex.EncodeToString(sum[:])
	wantStatus(t, byID(runMQTT(t.Context(), tg, &recorder{}).checks), "mqtt.tls", pass)

	tg.Pin = strings.Repeat("0", 64)
	got := byID(runMQTT(t.Context(), tg, &recorder{}).checks)
	wantStatus(t, got, "mqtt.tls", fail)
	wantStatus(t, got, "mqtt.login", fail)
	if !strings.Contains(got["mqtt.tls"].Detail, "not the pinned one") {
		t.Errorf("mqtt.tls = %q", got["mqtt.tls"].Detail)
	}
}

func TestSilenceFailsWithinTheTimeout(t *testing.T) {
	p := bambutest.New(t) // no snapshot, and nobody answers get_version
	tg := fakeTarget(p)
	// One second: enough for a loopback connect under -race on a slow CI
	// runner, so only the waits for answers can run out.
	tg.Timeout = time.Second
	start := time.Now()
	got := byID(runMQTT(t.Context(), tg, &recorder{}).checks)
	wantStatus(t, got, "mqtt.login", pass)
	wantStatus(t, got, "mqtt.status", fail)
	wantStatus(t, got, "mqtt.get_version", fail)
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("took %s; the timeout is 1s", took)
	}
}

func TestExtraClientsAreCounted(t *testing.T) {
	p := bambutest.New(t)
	p.SetSnapshot([]byte(statusReport))
	answerVersion(t, p)
	tg := fakeTarget(p)
	tg.Clients = 2
	got := byID(runMQTT(t.Context(), tg, &recorder{}).checks)
	if d := got["mqtt.clients"].Detail; !strings.HasPrefix(d, "2 of 2 ") {
		t.Fatalf("mqtt.clients = %q", d)
	}
}

func TestTLS13IsReportedAsNotOfferedByTheFake(t *testing.T) {
	p := bambutest.New(t) // the fake, like the printer's OpenSSL, stops at TLS 1.2
	c := probeTLS13(t.Context(), fakeTarget(p))
	if c.Status != info || !strings.Contains(c.Detail, "not offered") {
		t.Fatalf("mqtt.tls13 = %+v", c)
	}
}

func TestFullReportFollowsPython(t *testing.T) {
	parse := func(s string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	for doc, want := range map[string]bool{
		statusReport: true,
		`{"print":{"ams":{"ams":[{"id":"0","tray":[{"id":"0","tray_type":"PLA"}]}]}}}`:                 false, // no tray_exist_bits
		`{"print":{"ams":{"tray_exist_bits":"1","ams":[]}}}`:                                           false, // no units
		`{"print":{"ams":{"tray_exist_bits":"1","ams":[{"id":"0","tray":[{"id":"0","remain":50}]}]}}}`: false, // a delta
		`{"print":{"ams":{"tray_exist_bits":"1","ams":[{"id":"0","tray":[{"id":"0","state":3}]}]}}}`:   true,  // bare, empty
		`{"print":{"gcode_state":"IDLE"}}`:                                                             false,
	} {
		if got := isFullReport(parse(doc)); got != want {
			t.Errorf("isFullReport(%s) = %v, want %v", doc, got, want)
		}
	}
}
