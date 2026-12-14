package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/service"
	"github.com/layerdeck/cli/internal/telemetry"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

// ReleaseSpread is the longest wait between a release event and the look
// it starts: each client waits a random time up to it, so a release does
// not bring every client to the website at once.
const ReleaseSpread = 10 * time.Minute

// releaseDelay is how long after a release event for version on channel
// the update part looks for it, and false when it does not: auto_update
// is off, the channel is not the one cfg follows, or the version is not a
// release newer than current. rnd(n) is a random number in [0, n).
func releaseDelay(cfg config.Config, current, channel, ver string, rnd func(n int64) int64) (time.Duration, bool) {
	if cfg.AutoUpdate == nil || !*cfg.AutoUpdate {
		return 0, false
	}
	if channel != update.ChannelOf(cfg, current) {
		return 0, false
	}
	if _, err := version.Parse(ver); err != nil || update.Compare(ver, current) <= 0 {
		return 0, false
	}
	return time.Duration(rnd(int64(ReleaseSpread) + 1)), true
}

// release is the listener's release event: a newer release is out on a
// channel. It only moves the update part's next look earlier, by a random
// wait up to ReleaseSpread. That look reads and checks the signed
// manifest as every look does: the event says nothing of what to install.
func (d *Daemon) release(channel, ver string) {
	d.mu.Lock()
	cfg := d.good
	d.mu.Unlock()
	delay, ok := releaseDelay(cfg, d.o.Version, channel, ver, d.o.Rand)
	if !ok {
		logx.Infof("the website says layerdeck %s is out on the %s channel; not looked for (auto_update off, another channel, or not newer than %s)",
			ver, channel, d.o.Version)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.releaseStop != nil {
		if update.Compare(ver, d.releaseHint) > 0 {
			d.releaseHint = ver
		}
		return // a look is due already
	}
	d.releaseHint = ver
	logx.Infof("the website says layerdeck %s is out on the %s channel; looking for it in %s", ver, channel, delay.Round(time.Second))
	d.releaseStop = d.o.AfterFunc(delay, func() {
		d.mu.Lock()
		hint := d.releaseHint
		d.releaseStop = nil
		d.mu.Unlock()
		select {
		case d.updateHint <- hint:
		default: // a hinted look waits already
		}
	})
}

// remoteUpdate is the listener's update event: the website asks for an
// update now. With remote_update off it is refused. Otherwise the same
// verified install as layerdeck update runs at once (Options.Remote), and
// the daemon restarts with the new binary. Each state goes in a health
// report at once. A request that comes while one runs is answered by
// that one, under the newer request id.
func (d *Daemon) remoteUpdate(requestID string) {
	if !telemetry.UUIDRE.MatchString(requestID) {
		logx.Warnf("the website asked for an update with a request id that is not a uuid; ignored")
		return
	}
	d.mu.Lock()
	cfg, ctx := d.good, d.runCtx
	if d.remoteRunning {
		d.remoteID = requestID
		d.mu.Unlock()
		logx.Infof("the website asked for an update again (request %s); the one under way answers it", requestID)
		return
	}
	now := d.o.Now().UTC()
	if !cfg.RemoteUpdateOn() || d.o.Remote == nil {
		d.mu.Unlock()
		logx.Infof("the website asked for an update (request %s); refused, remote_update is off", requestID)
		d.setAttempt(ctx, update.Attempt{RequestID: requestID, Remote: true, State: update.StateRefused,
			Reason: update.ReasonRemoteOff, From: d.o.Version, StartedAt: now})
		return
	}
	d.remoteRunning, d.remoteID = true, requestID
	d.mu.Unlock()
	logx.Infof("the website asked for an update (request %s)", requestID)
	go d.runRemote(ctx, update.Attempt{RequestID: requestID, Remote: true, From: d.o.Version, StartedAt: now})
}

// runRemote runs the update the website asked for, as a.
func (d *Daemon) runRemote(ctx context.Context, a update.Attempt) {
	defer func() {
		d.mu.Lock()
		d.remoteRunning = false
		d.mu.Unlock()
	}()
	step := func(state, to string) {
		a.State, a.To = state, to
		d.setAttempt(ctx, a)
	}
	got, err := d.o.Remote(ctx, step)
	switch {
	case err != nil:
		a.State, a.Reason, a.Error = update.StateFailed, update.Reason(err), err.Error()
		logx.Warnf("the update the website asked for failed: %v", err)
	case got == "":
		a.State, a.To = update.StateUpToDate, ""
	default:
		a.State, a.To = update.StateRestarting, got
	}
	d.setAttempt(ctx, a)
	if a.State == update.StateRestarting {
		d.restartWhenQuiet(d.o.QuietWait) // as layerdeck update asks it
	}
}

// autoStep hears the steps of an automatic install: the attempt has no
// request id.
func (d *Daemon) autoStep(ctx context.Context) update.Step {
	started := time.Time{}
	return func(state, to string) {
		if started.IsZero() {
			started = d.o.Now().UTC()
		}
		d.setAttempt(ctx, update.Attempt{State: state, From: d.o.Version, To: to, StartedAt: started})
	}
}

// autoEnded records how an automatic look that started an install ended:
// restarting with applied, or failed with err.
func (d *Daemon) autoEnded(ctx context.Context, applied string, err error) {
	d.mu.Lock()
	a, ok := d.attempt, d.attemptOK
	d.mu.Unlock()
	if !ok || a.Remote || update.Ended(a.State) || a.State == update.StateRestarting {
		return // no install started in this look
	}
	switch {
	case applied != "":
		a.State, a.To = update.StateRestarting, applied
	case err != nil:
		a.State, a.Reason, a.Error = update.StateFailed, update.Reason(err), err.Error()
	default:
		return
	}
	d.setAttempt(ctx, a)
}

// setAttempt keeps a as the last update, with the newest request id of a
// remote one, saves it for status and the next start, and sends a health
// report at once.
func (d *Daemon) setAttempt(ctx context.Context, a update.Attempt) {
	d.mu.Lock()
	if a.Remote && d.remoteID != "" {
		a.RequestID = d.remoteID
	}
	a.At = d.o.Now().UTC()
	d.attempt, d.attemptOK = a, true
	d.mu.Unlock()
	if err := update.WriteAttempt(a); err != nil {
		logx.Warnf("could not save the update state %s (%v)", update.AttemptPath(), err)
	}
	if ctx != nil {
		d.reportNow(ctx)
	}
}

// loadAttempt reads the last update at the start: one that was restarting
// is done when this daemon runs its version (failed otherwise), and one
// cut off in the middle failed with stopped.
func (d *Daemon) loadAttempt() {
	a, ok := update.ReadAttempt()
	if !ok {
		return
	}
	now := d.o.Now()
	if b, changed := update.Restarted(a, d.o.Version, now); changed {
		a = b
		if a.State == update.StateDone {
			logx.Infof("the daemon runs %s now, the update to it is done", a.To)
		}
		if err := update.WriteAttempt(a); err != nil {
			logx.Warnf("could not save the update state %s (%v)", update.AttemptPath(), err)
		}
	} else if !update.Ended(a.State) {
		a.State, a.Reason, a.Error, a.At = update.StateFailed, update.ReasonStopped, "the daemon stopped in the middle of the update", now.UTC()
		if err := update.WriteAttempt(a); err != nil {
			logx.Warnf("could not save the update state %s (%v)", update.AttemptPath(), err)
		}
	}
	d.mu.Lock()
	d.attempt, d.attemptOK = a, true
	d.mu.Unlock()
}

// updateReport is the last update as a health report gives it; nil for
// none.
func (d *Daemon) updateReport() *telemetry.UpdateReport {
	d.mu.Lock()
	a, ok := d.attempt, d.attemptOK
	d.mu.Unlock()
	if !ok {
		return nil
	}
	return &telemetry.UpdateReport{RequestID: a.RequestID, State: a.State, From: a.From, To: a.To,
		Reason: a.Reason, At: a.At.UTC().Format(time.RFC3339)}
}

// serviceEvery is how long the service the settings name is kept before
// the service manager is asked again.
const serviceEvery = 5 * time.Minute

// refreshService asks the service manager how the service stands, at most
// every serviceEvery.
func (d *Daemon) refreshService(ctx context.Context, now time.Time) {
	if d.o.Service == nil {
		return
	}
	d.mu.Lock()
	due := d.svcAt.IsZero() || now.Sub(d.svcAt) >= serviceEvery || now.Before(d.svcAt)
	d.mu.Unlock()
	if !due {
		return
	}
	svc := d.o.Service(ctx)
	d.mu.Lock()
	d.svc, d.svcAt, d.svcKnown = svc, now, true
	d.mu.Unlock()
}

// serviceKind is the service in a health report's words: its kind, and
// whether Layerdeck wrote it (layerdeck) or it is managed elsewhere
// (outside). With no service of Layerdeck's, a daemon a service started
// runs under one Layerdeck does not know: other, from outside.
func serviceKind(svc control.Service, known bool, runner string) (kind, managed string) {
	kind = telemetry.ServiceNone
	if known {
		switch svc.Manager {
		case service.Systemd:
			kind = telemetry.ServiceSystemdUser
		case service.Launchd:
			kind = telemetry.ServiceLaunchd
		case service.TaskScheduler:
			kind = telemetry.ServiceSchtasks
		}
		switch svc.State {
		case service.Installed:
			managed = telemetry.ManagedByLayerdeck
		case service.Managed:
			managed = telemetry.ManagedOutside
		default:
			kind = telemetry.ServiceNone
		}
	}
	if kind == telemetry.ServiceNone && runner == "service" {
		kind, managed = telemetry.ServiceOther, telemetry.ManagedOutside
	}
	return kind, managed
}

// settingsReport is the allow-listed settings a health report gives.
func (d *Daemon) settingsReport(cfg config.Config, parts []WorkerHealth) *telemetry.Settings {
	d.mu.Lock()
	svc, known := d.svc, d.svcKnown
	d.mu.Unlock()
	runner := ""
	if d.o.Launch != nil {
		runner = d.o.Launch().Runner
	} else {
		runner = launch.Current().Runner
	}
	kind, managed := serviceKind(svc, known, runner)
	followed := 0
	for _, p := range parts {
		if strings.HasPrefix(p.Name, "printer/") {
			followed++
		}
	}
	return &telemetry.Settings{
		AutoUpdate: cfg.AutoUpdate != nil && *cfg.AutoUpdate, UpdateChannel: update.ChannelOf(cfg, d.o.Version),
		CrashReports: cfg.CrashReportsOn(), RemoteUpdate: cfg.RemoteUpdateOn(),
		Service: kind, ServiceManaged: managed, PrintersFollowed: followed,
	}
}
