package bambu

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang/packets"
	"github.com/layerdeck/bambu-mqtt/mqtt"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/printer/driver"
	"github.com/layerdeck/cli/internal/telemetry"
)

// getVersion asks for the firmware modules, which name the AMS models.
const getVersion = `{"info":{"sequence_id":"1","command":"get_version"}}`

// session is one MQTT connection to a printer. It keeps the settings it
// connected with, for Preview.
type session struct {
	serial  string
	printer driver.Printer
	drv     *Driver
	client  *mqtt.Client
	in      chan []byte
	events  chan driver.Event
	ready   chan struct{} // closed with the first event
	lost    chan error    // the connection's end, from paho
	stop    chan struct{}
	done    chan struct{} // closed when run returns
	broken  chan struct{} // closed when a callback of the client panicked

	closeOnce sync.Once
	breakOnce sync.Once
	mu        sync.Mutex
	err       error
}

var _ driver.Previewer = (*session)(nil)

func (s *session) Events() <-chan driver.Event { return s.events }

func (s *session) Err() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *session) Close() error {
	s.shutdown()
	<-s.done
	return nil
}

// Preview reads the job's plate image and grams over FTPS, from the
// address the session connected to, within 60 s. It opens a connection of
// its own, so it may run beside the events and after Close.
func (s *session) Preview(ctx context.Context, job driver.Job) (driver.Preview, error) {
	return s.drv.preview(ctx, s.printer, job)
}

// shutdown stops the session and closes the client, once. It does not wait
// for run, which may call it, or may not have started.
func (s *session) shutdown() {
	s.closeOnce.Do(func() {
		close(s.stop)
		s.client.Close()
	})
}

func (s *session) end(err error) {
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}

// guard, deferred on a goroutine of the session's (run, or the MQTT
// client's for a callback), turns a panic there into the session's end:
// the watcher's Run returns the error and the daemon starts it again,
// where a panic left alone would end the daemon. The client is closed by
// run, on its way out, never from the client's own callback.
func (s *session) guard(where string) {
	if r := recover(); r != nil {
		telemetry.Capture("printer", r)
		s.end(logx.Recovered(where+" of printer "+s.serial, r))
		s.breakOnce.Do(func() { close(s.broken) })
	}
}

// Connect opens a session: TLS with the printer's pin, the access code, a
// full report and, briefly, the AMS models. It returns once the first event
// (a Snapshot) is ready.
func (d *Driver) Connect(ctx context.Context, p driver.Printer) (driver.Session, error) {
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
	model := p.AMSModel
	if model == "" {
		model = DefaultAMSModel
	}
	s := &session{
		serial: p.Serial, printer: p, drv: d, in: make(chan []byte, 256), events: make(chan driver.Event, 64), ready: make(chan struct{}),
		lost: make(chan error, 1), stop: make(chan struct{}), done: make(chan struct{}), broken: make(chan struct{}),
	}
	subscribed := make(chan error, 1)
	s.client = mqtt.New(mqtt.Options{
		Host: p.Address, AccessCode: p.AccessCode, Serial: p.Serial, Port: d.MQTTPort,
		ClientID: clientID(), TLSConfig: tlsCfg, Dialer: d.dialer(), ConnectTimeout: d.connectTimeout(),
		OnReport: func(payload []byte) {
			defer s.guard("the report callback")
			select {
			case s.in <- payload:
			case <-s.stop:
			}
		},
		OnConnect: func(err error) {
			defer s.guard("the connect callback")
			select {
			case subscribed <- err:
			default:
			}
		},
		OnConnectionLost: func(err error) {
			defer s.guard("the connection-lost callback")
			select {
			case s.lost <- err:
			default:
			}
		},
	})
	fail := func(err error) (driver.Session, error) {
		s.shutdown()
		return nil, err
	}
	if err := s.client.Connect(ctx); err != nil {
		if refused := t.refused(); refused != nil {
			return fail(refused)
		}
		if errors.Is(err, paho.ErrorRefusedBadUsernameOrPassword) || errors.Is(err, paho.ErrorRefusedNotAuthorised) {
			return fail(driver.ErrAccessRefused)
		}
		return fail(err)
	}
	// Connect returns before the subscription: a request sent earlier is
	// lost (the spike found this).
	select {
	case err := <-subscribed:
		if err != nil {
			return fail(err)
		}
	case <-s.broken:
		return fail(s.Err())
	case <-ctx.Done():
		return fail(ctx.Err())
	case <-time.After(d.connectTimeout()):
		return fail(errors.New("the printer accepted the connection but not the subscription"))
	}
	if err := publishWithin(ctx, s.client, []byte(getVersion), d.connectTimeout()); err != nil {
		return fail(err)
	}
	go s.run(d, model)
	select {
	case <-s.ready:
		return s, nil
	case <-s.done:
		err := s.Err()
		if err == nil {
			err = errors.New("the printer closed the connection")
		}
		return fail(err)
	case <-ctx.Done():
		_ = s.Close()
		return nil, ctx.Err()
	}
}

// run merges reports into a State and sends an Event for each, the first
// once the report is full (and get_version answered, or versionGrace
// passed). It ends the session after Resnapshot, for a fresh full report.
// Each report also goes to the session's LoadDetector; an event carries the
// loads finished since the last one, and the firmware.
// A session that ends itself closes its client, so no report waits on in.
// A panic in it, or in a callback of the client, ends the session with an
// error that names it.
func (s *session) run(d *Driver, model string) {
	defer close(s.done)
	defer close(s.events)
	defer s.shutdown()
	defer s.guard("the session")
	state := NewState()
	loads := NewLoadDetector() // a new session's first report is a baseline
	now := d.now()
	deadline := time.NewTimer(d.connectTimeout())
	defer deadline.Stop()
	resnapshot := time.NewTimer(d.resnapshot())
	defer resnapshot.Stop()
	var grace <-chan time.Time
	snapshot := true // the next event is the connection's first
	changed := false
	emit := func(trays bool, at time.Time) bool {
		ev := driver.Event{
			At: at, Job: state.Job(at), Trays: state.Report(model), TraysChanged: trays, Snapshot: snapshot,
			Loads: loads.Report(state), Firmware: state.Firmware(),
		}
		if snapshot {
			ev.TraysChanged = true
			close(s.ready)
			snapshot = false
		}
		select {
		case s.events <- ev:
			return true
		case <-s.stop:
			return false
		}
	}
	for {
		select {
		case <-s.stop:
			return
		case <-s.broken: // the callback's guard set the error
			return
		case err := <-s.lost:
			s.end(fmt.Errorf("the printer connection was lost: %w", err))
			return
		case <-deadline.C:
			// A full report waiting for get_version is left to the grace.
			if snapshot && !state.Complete() {
				s.end(errors.New("the printer sent no full AMS status. Is an AMS connected and LAN access on?"))
				return
			}
		case <-grace:
			if snapshot && !emit(changed, now()) {
				return
			}
			grace = nil
		case <-resnapshot.C:
			s.end(driver.ErrResnapshot)
			return
		case payload := <-s.in:
			var msg map[string]any
			if err := json.Unmarshal(payload, &msg); err != nil {
				logx.Infof("printer report not JSON (%v); skipped", err)
				continue
			}
			trays := state.Apply(msg)
			changed = changed || trays
			// The clock is read once per report: when it is a print report,
			// or when it is the one that completes the snapshot.
			var at time.Time
			if _, ok := msg["print"]; ok {
				at = now()
				loads.Observe(msg, state, at)
			} else if !snapshot {
				continue
			}
			if snapshot {
				if !state.Complete() {
					continue
				}
				if !state.HasModels() {
					if grace == nil {
						grace = time.After(d.versionGrace())
					}
					continue
				}
			}
			if at.IsZero() {
				at = now()
			}
			if !emit(trays, at) {
				return
			}
		}
	}
}

// clientID is a fresh MQTT client id, "layerdeck-<8 hex>" (Python's is
// "layerdeck-ams-<8 hex>").
func clientID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return "layerdeck-" + hex.EncodeToString(b)
}

// publishWithin bounds a publish, which has no deadline of its own.
func publishWithin(ctx context.Context, c *mqtt.Client, payload []byte, d time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return c.Publish(ctx, payload)
}
