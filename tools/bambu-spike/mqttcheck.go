package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	bambu "github.com/layerdeck/bambu-mqtt"
	"github.com/layerdeck/bambu-mqtt/mqtt"
)

// getVersion is what Python's ask_full_state sends first (sequence ids
// count from 1 there; bambu-mqtt's pushall on connect uses "0").
const getVersion = `{"info":{"sequence_id":"1","command":"get_version"}}`

// reportQueue holds the reports waiting to be read; the spike needs two, and
// a flood beyond this is dropped.
const reportQueue = 256

// watchedFields are the fields a watcher reads (docs/contracts/print-events.md
// and layerdeck_ams.py), reported as present or missing. Fields not listed
// are not judged: the report keeps the whole status.
var watchedFields = []string{
	"gcode_state", "task_id", "subtask_id", "subtask_name", "gcode_file", "gcode_start_time",
	"mc_percent", "mc_remaining_time", "layer_num", "total_layer_num", "mc_print_stage",
	"print_error", "ams", "vt_tray", "vir_slot", "nozzle_temper", "bed_temper",
	"home_flag", "fun", "ipcam", "net",
}

var clientSeq atomic.Int64

func clientID() string {
	return fmt.Sprintf("layerdeck-spike-%d-%d", time.Now().UnixNano(), clientSeq.Add(1))
}

type mqttResult struct {
	checks  []check
	status  []byte // the first status report, raw; nil when none came
	version []byte // the get_version reply, raw; nil when none came
}

func (r *mqttResult) add(id string, gate bool, s status, detail string) {
	r.checks = append(r.checks, check{ID: id, Gate: gate, Status: s, Detail: detail})
}

// runMQTT connects once as the driver will, asks for get_version (pushall
// goes out on connect), and waits for both answers.
func runMQTT(ctx context.Context, t target, rec *recorder) mqttResult {
	var res mqttResult
	reports := make(chan []byte, reportQueue)
	// Connect returns once the connection is up, before the report topic is
	// subscribed. A get_version sent in that gap is answered to nobody, so
	// the reply is lost; OnConnect says when the subscription and pushall
	// are done.
	ready := make(chan error, 1)
	client := mqtt.New(mqtt.Options{
		Host: t.Host, AccessCode: t.AccessCode, Serial: t.Serial, Port: t.MQTTPort,
		ClientID:       clientID(),
		TLSConfig:      rec.config("mqtt", t.Pin, t.LegacyCiphers),
		Dialer:         t.Dialer,
		ConnectTimeout: t.Timeout,
		OnConnect: func(err error) {
			select {
			case ready <- err:
			default:
			}
		},
		OnReport: func(p []byte) {
			select {
			case reports <- append([]byte(nil), p...):
			default:
			}
		},
	})
	err := client.Connect(ctx)
	switch hs, ok := rec.first("mqtt"); {
	case ok && hs.PinMismatch:
		res.add("mqtt.tls", true, fail, fmt.Sprintf("the certificate (sha256 %s…) is not the pinned one", hs.CertSHA))
	case ok:
		res.add("mqtt.tls", true, pass, hs.String())
	default:
		res.add("mqtt.tls", true, fail, errText(err, "no TLS handshake completed"))
	}
	if err != nil {
		res.add("mqtt.login", true, fail, err.Error())
		return res
	}
	defer client.Close()
	res.add("mqtt.login", true, pass, "the access code was accepted")

	subscribed := time.NewTimer(t.Timeout)
	defer subscribed.Stop()
	var notReady string
	select {
	case err := <-ready:
		if err != nil {
			notReady = err.Error()
		}
	case <-subscribed.C:
		notReady = fmt.Sprintf("the report topic was not subscribed within %s", t.Timeout)
	case <-ctx.Done():
		notReady = ctx.Err().Error()
	}
	if notReady != "" {
		res.add("mqtt.status", true, fail, notReady)
		res.add("mqtt.get_version", true, fail, notReady)
		return res
	}

	sent := true
	if err := publishWithin(ctx, client, []byte(getVersion), t.Timeout); err != nil {
		sent = false
		res.add("mqtt.get_version", true, fail, "sending get_version: "+err.Error())
	}
	var status, version map[string]any
	timer := time.NewTimer(t.Timeout)
	defer timer.Stop()
wait:
	for status == nil || (sent && version == nil) {
		select {
		case p := <-reports:
			var msg map[string]any
			if json.Unmarshal(p, &msg) != nil {
				continue
			}
			switch {
			case version == nil && isVersionReply(msg):
				version, res.version = msg, p
			case status == nil && isStatus(msg):
				status, res.status = msg, p
			}
		case <-timer.C:
			break wait
		case <-ctx.Done():
			break wait
		}
	}

	if status != nil {
		res.add("mqtt.status", true, pass, "a status report came in answer to pushall")
		res.add("mqtt.fields", false, info, fieldsDetail(status))
		res.add("mqtt.slots", false, info, slotsDetail(status))
		full := "the status is not a full AMS report by Python's rule (is_full_report): a capture keeps it as a delta"
		if isFullReport(status) {
			full = "the status is a full AMS report, as Python's capture expects"
		}
		res.add("mqtt.ams_full", false, info, full)
	} else {
		res.add("mqtt.status", true, fail, fmt.Sprintf("no status report within %s of pushall", t.Timeout))
	}
	if sent {
		if version != nil {
			res.add("mqtt.get_version", true, pass, versionDetail(version))
		} else {
			res.add("mqtt.get_version", true, fail, fmt.Sprintf("no get_version reply within %s", t.Timeout))
		}
	}
	if t.Clients > 0 {
		res.checks = append(res.checks, extraClients(ctx, t, rec))
	}
	return res
}

// extraClients opens more connections while the first is still open: the
// spec says Bambu printers accept few, and init has to probe a printer the
// daemon is already watching.
func extraClients(ctx context.Context, t target, rec *recorder) check {
	clients := make([]*mqtt.Client, t.Clients)
	connected := make([]bool, t.Clients)
	var wg sync.WaitGroup
	for i := range clients {
		clients[i] = mqtt.New(mqtt.Options{
			Host: t.Host, AccessCode: t.AccessCode, Port: t.MQTTPort, // no serial: connect only
			ClientID:       clientID(),
			TLSConfig:      rec.config("mqtt-extra", t.Pin, t.LegacyCiphers),
			Dialer:         t.Dialer,
			ConnectTimeout: t.Timeout,
		})
		wg.Go(func() { connected[i] = clients[i].Connect(ctx) == nil })
	}
	wg.Wait()
	n := 0
	for i, c := range clients {
		if connected[i] {
			n++
			c.Close()
		}
	}
	return check{ID: "mqtt.clients", Status: info,
		Detail: fmt.Sprintf("%d of %d extra connections were accepted while one was open", n, t.Clients)}
}

// probeTLS13 asks whether the printer offers TLS 1.3, with a bare handshake
// on the MQTT port and nothing sent after it.
func probeTLS13(ctx context.Context, t target) check {
	c := check{ID: "mqtt.tls13", Status: info}
	ctx, cancel := context.WithTimeout(ctx, t.Timeout)
	defer cancel()
	plain, err := t.Dialer.DialContext(ctx, "tcp", net.JoinHostPort(t.Host, orDefault(t.MQTTPort, bambu.MQTTPort)))
	if err != nil {
		c.Detail = "could not connect: " + err.Error()
		return c
	}
	defer func() { _ = plain.Close() }()
	conn := tls.Client(plain, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13}) // asks a version question only
	if err := conn.HandshakeContext(ctx); err != nil {
		c.Detail = "TLS 1.3 is not offered: " + err.Error()
		return c
	}
	_ = conn.Close()
	c.Detail = "TLS 1.3 is offered"
	return c
}

func printSection(msg map[string]any) map[string]any {
	pr, _ := msg["print"].(map[string]any)
	return pr
}

// isStatus: a status report, the answer to pushall. Its gcode_state is
// there on every model, AMS or not.
func isStatus(msg map[string]any) bool {
	_, ok := printSection(msg)["gcode_state"]
	return ok
}

func isVersionReply(msg map[string]any) bool {
	inf, _ := msg["info"].(map[string]any)
	return inf["command"] == "get_version"
}

// isFullReport is Python's is_full_report and AmsState._is_full: presence
// bits, and every unit listing its trays with their filament fields (or
// bare, when empty). A delta carries only the keys that changed.
func isFullReport(msg map[string]any) bool {
	ams, _ := printSection(msg)["ams"].(map[string]any)
	units, ok := ams["ams"].([]any)
	if !ok || len(units) == 0 {
		return false
	}
	if _, ok := ams["tray_exist_bits"]; !ok {
		return false
	}
	for _, u := range units {
		unit, ok := u.(map[string]any)
		if !ok {
			return false
		}
		trays, ok := unit["tray"].([]any)
		if !ok || len(trays) == 0 {
			return false
		}
		for _, tr := range trays {
			tray, ok := tr.(map[string]any)
			if !ok {
				return false
			}
			if _, typed := tray["tray_type"]; typed {
				continue
			}
			for k := range tray {
				if k != "id" && k != "state" {
					return false
				}
			}
		}
	}
	return true
}

func fieldsDetail(status map[string]any) string {
	pr := printSection(status)
	var present, missing []string
	for _, f := range watchedFields {
		if _, ok := pr[f]; ok {
			present = append(present, f)
		} else {
			missing = append(missing, f)
		}
	}
	return fmt.Sprintf("present: %s; missing: %s; %d fields in all",
		joinOrNone(present), joinOrNone(missing), len(pr))
}

func idsOf(list []any) string {
	var ids []string
	for _, item := range list {
		if m, ok := item.(map[string]any); ok {
			ids = append(ids, fmt.Sprint(m["id"]))
		}
	}
	return strings.Join(ids, ",")
}

func slotsDetail(status map[string]any) string {
	pr := printSection(status)
	var parts []string
	if ams, ok := pr["ams"].(map[string]any); ok {
		units, _ := ams["ams"].([]any)
		for _, u := range units {
			unit, _ := u.(map[string]any)
			trays, _ := unit["tray"].([]any)
			parts = append(parts, fmt.Sprintf("AMS unit %v: trays %s", unit["id"], idsOf(trays)))
		}
		if now, ok := ams["tray_now"]; ok {
			parts = append(parts, fmt.Sprintf("tray_now %v", now))
		}
	} else {
		parts = append(parts, "no ams section")
	}
	if vt, ok := pr["vt_tray"].(map[string]any); ok {
		parts = append(parts, fmt.Sprintf("vt_tray id %v", vt["id"]))
	}
	if vs, ok := pr["vir_slot"].([]any); ok {
		parts = append(parts, "vir_slot ids "+idsOf(vs))
	}
	return strings.Join(parts, "; ")
}

// versionDetail names the modules and the product. Firmware versions stay
// in the report's get_version, which keeps them unredacted: written into a
// sentence they would read as IP addresses to the redaction.
func versionDetail(reply map[string]any) string {
	inf, _ := reply["info"].(map[string]any)
	mods, _ := inf["module"].([]any)
	var parts []string
	for _, m := range mods {
		mod, _ := m.(map[string]any)
		s := fmt.Sprint(mod["name"])
		if pn, ok := mod["product_name"]; ok {
			s += fmt.Sprintf(" (%v)", pn)
		}
		parts = append(parts, s)
	}
	return fmt.Sprintf("%d modules: %s; firmware versions are in get_version below", len(parts), joinOrNone(parts))
}
