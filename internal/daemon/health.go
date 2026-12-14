package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/telemetry"
)

// HealthName is the part that tells the server the daemon's health, and
// sends the crash reports waiting when crash_reports is on.
const HealthName = "health"

// healthTick is how often the health part looks at the daemon's health.
const healthTick = 5 * time.Second

// reporting is what the health part keeps across its restarts, for the
// daemon's run: a 404 stops the reports until the next start whatever
// restarts the part.
type reporting struct {
	server     string // the server the schedules are for
	health     *telemetry.Schedule
	crashGone  bool      // the server answered 404 to a crash report
	crashHold  time.Time // no crash report is sent before
	outcome    string    // how the server took the last health report
	outcomeAt  time.Time
	crashesOff bool // crash_reports was off at the last look
}

// healthWorker sends POST /v1/bridge/health when the daemon starts, when
// its health changes (debounced) and every heartbeat, and the crash queue
// when crash_reports is on. Its fingerprint is the server and the token's
// mark, so a relink starts it again; the schedule stays with the daemon.
type healthWorker struct {
	d  *Daemon
	fp string
}

func (w *healthWorker) Name() string        { return HealthName }
func (w *healthWorker) Fingerprint() string { return w.fp }

func (w *healthWorker) Run(ctx context.Context, report func(state, detail string)) error {
	d := w.d
	tick := time.NewTicker(d.o.HealthTick)
	defer tick.Stop()
	report("running", "")
	for {
		w.round(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		case <-telemetry.Recorded():
		}
	}
}

// round is one look: the health report when it is due, then the crash
// reports when there are any and they are on.
func (w *healthWorker) round(ctx context.Context) {
	d := w.d
	server, token, _ := d.settings()
	if token == "" {
		// Not linked, a config that cannot be read, or a token the server
		// refused: nothing can be posted until that changes.
		return
	}
	now := d.o.Now()
	d.refreshService(ctx, now)
	d.postHealth(ctx, server, token, false)
	w.crashes(ctx, server, token, now)
}

// reportNow sends a health report at once, past the debounce: an
// update's state changed. A 404 or a 429's wait still holds it.
func (d *Daemon) reportNow(ctx context.Context) {
	server, token, _ := d.settings()
	if token == "" {
		return
	}
	d.postHealth(ctx, server, token, true)
}

// postHealth sends the health report when the schedule says it is due,
// or, urgent, whenever the server takes one now. One goes at a time.
func (d *Daemon) postHealth(ctx context.Context, server, token string, urgent bool) {
	d.postMu.Lock()
	defer d.postMu.Unlock()
	now := d.o.Now()
	d.mu.Lock()
	if d.reports.server != server {
		d.reports = reporting{server: server, health: d.schedule()}
	}
	sched := d.reports.health
	d.mu.Unlock()

	h := d.healthReport(now)
	fp := telemetry.Fingerprint(h)
	due := sched.Due(now, fp)
	if urgent {
		due = sched.Open(now)
	}
	if !due {
		return
	}
	o := telemetry.PostHealth(ctx, d.o.Client, server, token, h)
	if ctx.Err() != nil {
		return
	}
	sched.Done(now, fp, o)
	d.mu.Lock()
	d.reports.outcome, d.reports.outcomeAt = o.Kind, now
	d.mu.Unlock()
	switch o.Kind {
	case telemetry.TooOld:
		logx.Infof("the server %s does not take health reports (HTTP 404); none is sent until the daemon starts again", api.Shown(server))
	case telemetry.Limited:
		logx.Infof("the server asked to wait %s before the next health report", o.RetryAfter)
	}
}

func (d *Daemon) schedule() *telemetry.Schedule {
	s := telemetry.NewSchedule()
	if d.o.HealthDebounce > 0 {
		s.Debounce = d.o.HealthDebounce
	}
	if d.o.HealthEvery > 0 {
		s.Heartbeat = d.o.HealthEvery
	}
	if d.o.HealthRetry > 0 {
		s.Retry = d.o.HealthRetry
	}
	return s
}

// crashes sends the waiting crash reports while crash_reports is on, and
// drops them when it is off: nothing is sent unless a person said yes.
func (w *healthWorker) crashes(ctx context.Context, server, token string, now time.Time) {
	d := w.d
	cfg, err := config.Load()
	if err != nil {
		return
	}
	q := telemetry.DefaultQueue()
	if !cfg.CrashReportsOn() {
		d.mu.Lock()
		first := !d.reports.crashesOff
		d.reports.crashesOff = true
		d.mu.Unlock()
		if first {
			if err := q.Clear(); err != nil {
				logx.Warnf("the crash reports waiting could not be dropped (%v)", err)
			}
		}
		return
	}
	d.mu.Lock()
	d.reports.crashesOff = false
	gone, hold := d.reports.crashGone, d.reports.crashHold
	clientID := d.clientID
	d.mu.Unlock()
	if gone || now.Before(hold) || len(q.Pending()) == 0 {
		return
	}
	o := telemetry.SendCrashes(ctx, d.o.Client, server, token, clientID, q)
	if ctx.Err() != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	switch o.Kind {
	case telemetry.Accepted:
	case telemetry.TooOld:
		d.reports.crashGone = true
		logx.Infof("the server %s does not take crash reports (HTTP 404); none is sent until the daemon starts again", api.Shown(server))
	case telemetry.Limited:
		d.reports.crashHold = now.Add(o.RetryAfter)
	default:
		d.reports.crashHold = now.Add(telemetry.RetryEvery)
	}
}

// setClientID keeps the client id the event stream's hello gave.
func (d *Daemon) setClientID(id string) {
	d.mu.Lock()
	d.clientID = id
	d.mu.Unlock()
}

// healthReport is the daemon's health now: the problems status shows
// (by code), and each worker by kind, with its printer's server id.
func (d *Daemon) healthReport(now time.Time) telemetry.Health {
	st := d.Status()
	ids := make([]string, 0, len(st.Problems))
	for _, p := range st.Problems {
		ids = append(ids, p.ID)
	}
	d.mu.Lock()
	clientID, cfg := d.clientID, d.good
	d.mu.Unlock()
	parts := d.sup.Health()
	return telemetry.Clean(telemetry.Health{
		ClientID: clientID, Version: d.o.Version, Problems: ids,
		Workers: healthWorkers(parts, cfg), Settings: d.settingsReport(cfg, parts), Update: d.updateReport(),
		SentAt: now.UTC().Format(time.RFC3339),
	})
}

// healthWorkers is the supervisor's workers as a health report gives
// them: the kind for the name, the printer's server id (never its
// serial) for a printer's part, and one of the contract's four states.
// The health part itself is left out.
func healthWorkers(parts []WorkerHealth, cfg config.Config) []telemetry.Worker {
	ids := map[string]string{}
	for _, p := range cfg.Printers {
		ids[p.Serial] = p.PrinterID
	}
	out := []telemetry.Worker{}
	for _, p := range parts {
		if p.Name == HealthName {
			continue
		}
		kind, serial, printer := cutName(p.Name)
		w := telemetry.Worker{Name: kind, State: healthState(p.State, p.Restarts), Restarts: p.Restarts}
		if printer {
			w.PrinterID = ids[serial]
		}
		if !p.LastFailure.IsZero() {
			w.LastFailureAt = p.LastFailure.UTC().Format(time.RFC3339)
		}
		out = append(out, w)
	}
	return out
}

// cutName is a worker name's kind and, for "printer/<serial>", the
// serial.
func cutName(name string) (kind, serial string, printer bool) {
	kind, serial, found := strings.Cut(name, "/")
	if kind == "printer" && found {
		return kind, serial, true
	}
	return kind, "", false
}

// healthState is a worker's state as a health report gives it: failed
// and stopped as they are, a paused printer stopped, a start after a
// failure restarting, and every state a working part reports running.
func healthState(state string, restarts int) string {
	switch state {
	case StateFailed:
		return telemetry.Failed
	case StateStopped, StatePaused:
		return telemetry.Stopped
	case StateStarting:
		if restarts > 0 {
			return telemetry.Restarting
		}
	}
	return telemetry.Running
}

// reportsStatus is the Reports part of the daemon's status.
func (d *Daemon) reportsStatus(cfg config.Config) control.Reports {
	d.mu.Lock()
	defer d.mu.Unlock()
	return control.Reports{CrashReports: cfg.CrashReportsOn(), Health: d.reports.outcome, HealthAt: stamp(d.reports.outcomeAt)}
}
