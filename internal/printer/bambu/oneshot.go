package bambu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/layerdeck/bambu-mqtt/mqtt"
	"github.com/layerdeck/cli/internal/printer/driver"
)

// Conn is a one-shot connection to a printer, for a command a person runs
// (layerdeck ams): every report as the printer sent it, and commands to
// the printer. It checks the certificate as a session does, before the
// access code is sent, and waits for nothing but the subscription: what
// to wait for is the caller's (Python 1.6.13's Printer and Bridge.once).
type Conn struct {
	serial string
	client *mqtt.Client
	// The MQTT callback only appends to queue and nudges ready, so it
	// never waits for a reader; pump hands the queue to msgs in order.
	qmu   sync.Mutex
	queue []Message
	ready chan struct{}
	msgs  chan Message
	lost  chan error
	stop  chan struct{}
	once  sync.Once
	now   func() time.Time
	// wait bounds the full report, and grace the wait for get_version
	// after it.
	wait, grace time.Duration

	mu  sync.Mutex
	seq int
}

// Message is one report: when it came, its bytes, and the JSON object.
type Message struct {
	At  time.Time
	Raw []byte
	Msg map[string]any
}

// Open connects to p, asks for its full report (pushall, as the client
// does on connect) and for get_version, and returns once the report topic
// is subscribed. A certificate that is not trusted is a *driver.TrustError
// and the access code is not sent.
func (d *Driver) Open(ctx context.Context, p driver.Printer) (*Conn, error) {
	switch {
	case p.Address == "":
		return nil, driver.ErrNoAddress
	case p.AccessCode == "":
		return nil, driver.ErrNoAccessCode
	}
	t := &trust{}
	tlsCfg, err := t.config(p, p.CertSHA256)
	if err != nil {
		return nil, err
	}
	c := newConn(p.Serial, d.now(), d.connectTimeout(), d.versionGrace())
	subscribed := make(chan error, 1)
	c.client = mqtt.New(mqtt.Options{
		Host: p.Address, AccessCode: p.AccessCode, Serial: p.Serial, Port: d.MQTTPort,
		ClientID: clientID(), TLSConfig: tlsCfg, Dialer: d.dialer(), ConnectTimeout: d.connectTimeout(),
		OnReport: c.report,
		OnConnect: func(err error) {
			select {
			case subscribed <- err:
			default:
			}
		},
		OnConnectionLost: func(err error) {
			select {
			case c.lost <- fmt.Errorf("the printer connection was lost: %w", err):
			default:
			}
		},
	})
	fail := func(err error) (*Conn, error) {
		c.Close()
		return nil, err
	}
	if err := c.client.Connect(ctx); err != nil {
		if refused := t.refused(); refused != nil {
			return fail(refused)
		}
		if errors.Is(err, paho.ErrorRefusedBadUsernameOrPassword) || errors.Is(err, paho.ErrorRefusedNotAuthorised) {
			return fail(driver.ErrAccessRefused)
		}
		return fail(err)
	}
	timer := time.NewTimer(d.connectTimeout())
	defer timer.Stop()
	select {
	case err := <-subscribed:
		// A failed pushall only makes the full report later.
		if err != nil && !errors.Is(err, mqtt.ErrPushAll) {
			return fail(err)
		}
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-timer.C:
		return fail(errors.New("the printer accepted the connection but not the subscription"))
	}
	if err := publishWithin(ctx, c.client, []byte(getVersion), d.connectTimeout()); err != nil {
		return fail(err)
	}
	return c, nil
}

// newConn is a Conn whose pump runs until Close.
func newConn(serial string, now func() time.Time, wait, grace time.Duration) *Conn {
	c := &Conn{serial: serial, ready: make(chan struct{}, 1), msgs: make(chan Message), lost: make(chan error, 1),
		stop: make(chan struct{}), now: now, seq: 10, wait: wait, grace: grace}
	go c.pump()
	return c
}

// report queues one report for Messages, in order, and never waits: a
// slow reader (a person at a prompt) must not stall the MQTT client. One
// that is not a JSON object is skipped. The queue grows while nobody
// reads; a one-shot command reads it all before it ends.
func (c *Conn) report(payload []byte) {
	var msg map[string]any
	if json.Unmarshal(payload, &msg) != nil || msg == nil {
		return
	}
	m := Message{At: c.now(), Raw: append([]byte(nil), payload...), Msg: msg}
	c.qmu.Lock()
	c.queue = append(c.queue, m)
	c.qmu.Unlock()
	select {
	case c.ready <- struct{}{}:
	default:
	}
}

// pump hands the queued reports to Messages, in order, until Close.
func (c *Conn) pump() {
	for {
		c.qmu.Lock()
		batch := c.queue
		c.queue = nil
		c.qmu.Unlock()
		if len(batch) == 0 {
			select {
			case <-c.ready:
				continue
			case <-c.stop:
				return
			}
		}
		for _, m := range batch {
			select {
			case c.msgs <- m:
			case <-c.stop:
				return
			}
		}
	}
}

// Messages gives every report, in the order the printer sent them.
func (c *Conn) Messages() <-chan Message { return c.msgs }

// ReportWait is how long a full report may take to come: the connect
// timeout.
func (c *Conn) ReportWait() time.Duration { return c.wait }

// Lost gives the connection's end, once.
func (c *Conn) Lost() <-chan error { return c.lost }

// Request sends a command, each section given the next sequence_id (from
// 11, as Python's Printer.request).
func (c *Conn) Request(ctx context.Context, cmd map[string]any) error {
	c.mu.Lock()
	c.seq++
	seq := fmt.Sprint(c.seq)
	c.mu.Unlock()
	out := map[string]any{}
	for k, v := range cmd {
		if section, ok := v.(map[string]any); ok {
			copied := map[string]any{"sequence_id": seq}
			for sk, sv := range section {
				copied[sk] = sv
			}
			v = copied
		}
		out[k] = v
	}
	payload, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return publishWithin(ctx, c.client, payload, connectTimeout)
}

// ErrNoFullReport: the printer sent no full AMS status in time.
var ErrNoFullReport = errors.New("the printer sent no full AMS status. Is an AMS connected and LAN access on?")

// Snapshot merges reports into st until it holds a full report and the AMS
// models get_version names, or until the version grace after the full
// report (Python's wait_for_snapshot). each, when set, sees every report
// after it is merged, with whether a tray changed. No full report within
// the connect timeout is ErrNoFullReport.
func (c *Conn) Snapshot(ctx context.Context, st *State, each func(m Message, changed bool)) error {
	deadline := time.NewTimer(c.wait)
	defer deadline.Stop()
	var grace <-chan time.Time
	for !st.Complete() || !st.HasModels() {
		if st.Complete() && grace == nil {
			t := time.NewTimer(c.grace)
			defer t.Stop()
			grace = t.C
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-c.lost:
			return err
		case <-grace:
			return nil
		case <-deadline.C:
			if st.Complete() {
				return nil
			}
			return ErrNoFullReport
		case m := <-c.msgs:
			changed := st.Apply(m.Msg)
			if each != nil {
				each(m, changed)
			}
		}
	}
	return nil
}

// Refresh asks for a full report again and merges every report into st
// up to and including the full report that answers it: the printer sends
// its reports in order, so st is then as current as the printer's answer.
// each, when set, sees every report after it is merged, with whether a
// tray changed. No full report within the connect timeout is
// ErrNoFullReport.
func (c *Conn) Refresh(ctx context.Context, st *State, each func(m Message, changed bool)) error {
	if err := publishWithin(ctx, c.client, []byte(mqtt.PushAll), c.wait); err != nil {
		return err
	}
	deadline := time.NewTimer(c.wait)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-c.lost:
			return err
		case <-deadline.C:
			return ErrNoFullReport
		case m := <-c.msgs:
			changed := st.Apply(m.Msg)
			if each != nil {
				each(m, changed)
			}
			if IsFullReport(m.Msg) {
				return nil
			}
		}
	}
}

// Close ends the connection; it is safe to call twice.
func (c *Conn) Close() {
	c.once.Do(func() {
		close(c.stop)
		if c.client != nil {
			c.client.Close()
		}
	})
}
