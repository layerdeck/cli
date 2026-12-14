// Package daemon is `layerdeck run`: the one background process per
// computer. It serves the control socket, holds the website's event
// stream open (the listener), runs the outbox loop, and supervises the
// printer watchers. One part failing never stops the others. It reads the
// config every few seconds and on config.reload, and restarts only the
// parts a change affects. Its account part rereads the account's printers
// every few minutes and writes them into the config, under the config's
// lock (config.Update); once the server has answered, only those printers
// are followed.
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/account"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/problem"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/update"
)

// The names of the daemon's own parts in the supervisor and in status.
const (
	ListenerName = "listener"
	OutboxName   = "outbox"
)

// Options configure a Daemon. A zero value takes the default it notes.
type Options struct {
	Client   *api.Client
	Store    *outbox.Store
	Script   string     // how the client names itself on the event stream: "layerdeck"
	Version  string     // this binary's version
	Stderr   io.Writer  // where the listener says what a person must fix; io.Discard
	Socket   string     // the control socket: control.Path() in production
	Watchers WatcherSet // NoWatchers{}

	ConfigPoll   time.Duration // between looks at the config: 2 s
	RestartFirst time.Duration // a failed part's first wait: 1 s
	RestartMax   time.Duration // its longest: 5 min
	PauseWait    time.Duration // how long printer.pause waits for a watcher to stop: 5 s

	// Loop holds the outbox loop's timings (zero: Python's); its Settings,
	// Wake and OnFlush are the daemon's own.
	Loop    outbox.LoopOptions
	Silence time.Duration                                   // the listener's dead-stream time: 60 s
	Wait    func(ctx context.Context, d time.Duration) bool // the listener's sleep between connections
	Launch  func() launch.Info                              // launch.Current
	OnReady func()                                          // called once the socket is served and the parts started

	// Account reads the account's printers (account.Fetch); nil runs no
	// account part, and every printer of the config is followed.
	Account      func(ctx context.Context, server, token string) ([]account.Remote, error)
	AccountEvery time.Duration // between reads of the account's printers: 5 min

	// Update is one look for a newer release (update.Auto.Check): it
	// installs one once quiet says a restart loses nothing, and returns
	// its version; the daemon then restarts. It runs while the config's
	// auto_update is true; nil runs no update part.
	Update      func(ctx context.Context, l update.LookOptions) (string, error)
	UpdateEvery time.Duration // between looks: update.LookEvery

	// Remote is the install the website asks for with the event stream's
	// update event (update.Auto.InstallNow): it returns the version it
	// installed, "" when this one is the newest, and the daemon then
	// restarts. nil, or remote_update off, refuses every request.
	Remote func(ctx context.Context, step update.Step) (string, error)
	// Rand is a random number in [0, n), for the wait after a release
	// event (rand.Int64N). AfterFunc runs f after d and returns what
	// stops it (time.AfterFunc). Tests swap both.
	Rand      func(n int64) int64
	AfterFunc func(d time.Duration, f func()) (stop func() bool)
	// Service is the background service as its manager reports it, for
	// the settings a health report gives; nil reports none.
	Service func(ctx context.Context) control.Service

	// HealthTick is how often the health part looks at the daemon's
	// health: 5 s. HealthDebounce, HealthEvery and HealthRetry override
	// telemetry.Debounce, Heartbeat and RetryEvery; Now is the clock the
	// schedule reads (time.Now).
	HealthTick, HealthDebounce, HealthEvery, HealthRetry time.Duration
	Now                                                  func() time.Time

	// Executable is the binary this daemon runs, for status and
	// daemon.restart (hint.Program in production).
	Executable string
	// QuietWait is how long daemon.restart waits for quiet before it
	// restarts anyway: 2 min. QuietPoll is how often it looks: 1 s.
	QuietWait, QuietPoll time.Duration
}

// Daemon is one run of `layerdeck run`.
type Daemon struct {
	o       Options
	runID   string
	started time.Time
	sup     *Supervisor
	wake    chan struct{} // the outbox loop's: a poke, a hello, a config change
	reload  chan struct{}
	// restart ends Run with ErrRestart, once quiet: daemon.restart, or an
	// update installed by the daemon itself (restart.go).
	restart chan struct{}
	// accountWake makes the account part read now: the server took a
	// paused token again.
	accountWake chan struct{}

	mu        sync.Mutex
	cfg       config.Config
	cfgErr    error
	good      config.Config // the config read last without an error
	rejected  string        // the digest of a token the server refused; "" for none
	lastTest  time.Time
	nextTry   time.Time
	lastError string
	// account is the account's serials as the server gave them last; nil
	// until it has answered once.
	account map[string]bool
	// pauses is when each lease on a paused printer ends, by serial and
	// lease id (pause.go).
	pauses map[string]map[string]time.Time
	// restartWanted is set once a restart waits for quiet, until
	// restartBy at the latest (zero: no bound) (restart.go).
	restartWanted bool
	restartBy     time.Time
	// stopped is closed when Run returns.
	stopped chan struct{}
	// clientID is the id the event stream's hello gave last.
	clientID string
	// reports is the health part's schedule and outcomes (health.go).
	reports reporting
	// postMu lets one health report go at a time: the health part's and
	// one an update's state sends at once.
	postMu sync.Mutex
	// runCtx is Run's context, for an update the website asks for.
	runCtx context.Context
	// attempt is the last update, as the health report gives it
	// (remote.go); attemptOK says there is one.
	attempt   update.Attempt
	attemptOK bool
	// remoteRunning is set while an update the website asked for runs,
	// remoteID the newest request id it answers.
	remoteRunning bool
	remoteID      string
	// releaseHint is the newest version a release event named, and
	// releaseStop stops the wait before the look it starts (nil while
	// none waits). updateHint hands the update part that version.
	releaseHint string
	releaseStop func() bool
	updateHint  chan string
	// svc is the background service as its manager last said, at svcAt.
	svc      control.Service
	svcAt    time.Time
	svcKnown bool
}

// New is a daemon with o's defaults filled in. Nothing runs until Run.
func New(o Options) *Daemon {
	if o.Watchers == nil {
		o.Watchers = NoWatchers{}
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	if o.Script == "" {
		o.Script = "layerdeck"
	}
	if o.ConfigPoll == 0 {
		o.ConfigPoll = 2 * time.Second
	}
	if o.PauseWait <= 0 {
		o.PauseWait = pauseWait
	}
	if o.RestartFirst == 0 {
		o.RestartFirst = time.Second
	}
	if o.RestartMax == 0 {
		o.RestartMax = 5 * time.Minute
	}
	if o.AccountEvery <= 0 {
		o.AccountEvery = 5 * time.Minute
	}
	if o.UpdateEvery <= 0 {
		o.UpdateEvery = update.LookEvery
	}
	if o.QuietWait <= 0 {
		o.QuietWait = 2 * time.Minute
	}
	if o.QuietPoll <= 0 {
		o.QuietPoll = time.Second
	}
	if o.HealthTick <= 0 {
		o.HealthTick = healthTick
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Rand == nil {
		o.Rand = rand.Int64N
	}
	if o.AfterFunc == nil {
		o.AfterFunc = func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }
	}
	return &Daemon{o: o, runID: control.NewRunID(), started: time.Now(),
		sup:  NewSupervisor(o.RestartFirst, o.RestartMax),
		wake: make(chan struct{}, 1), reload: make(chan struct{}, 1), restart: make(chan struct{}, 1),
		accountWake: make(chan struct{}, 1), stopped: make(chan struct{}), updateHint: make(chan string, 1), runCtx: context.Background()}
}

// RunID names this run on the socket, in status and in the log.
func (d *Daemon) RunID() string { return d.runID }

// Run serves the control socket and keeps the parts running until ctx
// ends. It fails at once with control.ErrAlreadyRunning when another
// daemon serves the socket, and later only when the socket stops serving.
func (d *Daemon) Run(ctx context.Context) error {
	srv, err := control.Listen(d.o.Socket, d.runID, d)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer close(d.stopped)
	d.mu.Lock()
	d.runCtx = ctx
	d.mu.Unlock()
	defer d.stopReleaseWait()
	d.loadAttempt()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ctx) }()
	stop := func() {
		d.sup.Stop()
		_ = srv.Close()
	}
	seen := d.load()
	d.sup.Reconcile(ctx, d.workers())
	logx.Infof("the Layerdeck daemon %s is running (run %s, control socket %s)", d.o.Version, d.runID, d.o.Socket)
	if d.o.OnReady != nil {
		d.o.OnReady()
	}
	tick := time.NewTicker(d.o.ConfigPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			stop()
			logx.Infof("the Layerdeck daemon stopped (run %s)", d.runID)
			return nil
		case err := <-served:
			if ctx.Err() != nil {
				continue // stopping: the next turn returns
			}
			stop()
			return fmt.Errorf("the control socket %s stopped serving (%w)", d.o.Socket, err)
		case <-d.restart:
			stop()
			logx.Infof("the Layerdeck daemon stopped to start again with the updated binary (run %s)", d.runID)
			return ErrRestart
		case <-tick.C:
		case <-d.reload:
		}
		if now := d.load(); now != seen {
			seen = now
			logx.Infof("the config changed; applying it")
			d.sup.Reconcile(ctx, d.workers())
			d.Poke()
		}
	}
}

// stopReleaseWait stops the wait a release event started.
func (d *Daemon) stopReleaseWait() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.releaseStop != nil {
		d.releaseStop()
		d.releaseStop = nil
	}
}

// Poke is outbox.poke: send the outbox now.
func (d *Daemon) Poke() {
	select {
	case d.wake <- struct{}{}:
	default: // a flush is already asked for
	}
}

// Reload is config.reload: read the config now, not at the next look.
func (d *Daemon) Reload() {
	select {
	case d.reload <- struct{}{}:
	default:
	}
}

// digest is a hash of parts, kept in memory only: a fingerprint or a
// token's mark, never shown or sent.
func digest(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// tokenDigest marks a token without keeping it; "" for no token.
func tokenDigest(token string) string {
	if token == "" {
		return ""
	}
	return digest("token", token)[:16]
}

// load reads the config and returns its digest: what the server, the
// token, the printers and the account's printers are, and whether it could
// be read.
func (d *Daemon) load() string {
	cfg, err := config.Load()
	d.mu.Lock()
	d.cfg, d.cfgErr = cfg, err
	if err == nil {
		d.good = cfg
	}
	followed := "every printer"
	if d.account != nil {
		followed = strings.Join(slices.Sorted(maps.Keys(d.account)), ",")
	}
	paused := strings.Join(d.paused(time.Now()), ",")
	d.mu.Unlock()
	token, tokenErr := cfg.TokenValue()
	printers, _ := json.Marshal(cfg.Printers)
	auto := cfg.AutoUpdate != nil && *cfg.AutoUpdate
	return digest(fmt.Sprint(err), cfg.ServerOrDefault(), token, fmt.Sprint(tokenErr), string(printers), followed, paused, fmt.Sprint(auto))
}

// followAccount follows only serials from now on, and reads the config at
// once: the account part may have just written a new printer into it.
func (d *Daemon) followAccount(serials map[string]bool) {
	d.mu.Lock()
	d.account = serials
	d.mu.Unlock()
	d.Reload()
}

// accountKnown says whether the server has given the account's printers.
func (d *Daemon) accountKnown() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.account != nil
}

// workers is what should run for the config load read last. A config that
// cannot be read changes the listener only, which says so: the printer
// watchers keep the last good config's printers, so that a config saved
// half-written, or broken by hand, does not stop them and lose the job
// events they have not yet saved. Once the server has given the account's
// printers, only those are followed. A paused printer's part waits.
func (d *Daemon) workers() []Worker {
	d.mu.Lock()
	cfg, err := d.cfg, d.cfgErr
	watched := cfg
	if err != nil {
		watched.Printers = d.good.Printers
	}
	if d.account != nil {
		var followed []config.Printer
		for _, p := range watched.Printers {
			if d.account[p.Serial] {
				followed = append(followed, p)
			}
		}
		watched.Printers = followed
	}
	paused := d.paused(time.Now())
	d.mu.Unlock()
	token, tokenErr := cfg.TokenValue()
	ws := []Worker{
		&listenerWorker{d: d, token: tokenDigest(token),
			fp: digest(fmt.Sprint(err), cfg.ServerOrDefault(), token, fmt.Sprint(tokenErr))},
		&outboxWorker{d: d},
	}
	if d.o.Account != nil {
		ws = append(ws, &accountWorker{d: d, fp: digest(cfg.ServerOrDefault(), tokenDigest(token))})
	}
	ws = append(ws, &healthWorker{d: d, fp: digest(cfg.ServerOrDefault(), tokenDigest(token))})
	if d.o.Update != nil && err == nil && cfg.AutoUpdate != nil && *cfg.AutoUpdate {
		ws = append(ws, &updateWorker{d: d})
	}
	return append(ws, withPauses(d.o.Watchers.Workers(watched), paused)...)
}

// Settings is the server and token to send with, read afresh: no token
// while the server refuses it, so nothing is sent until a relink or until
// the event stream connects with that token again (accepted), and no
// server or token when the config cannot be used. It changes nothing, so
// the outbox loop and every printer watcher may call it at once.
func (d *Daemon) Settings() (server, token string) {
	server, token, _ = d.settings()
	return server, token
}

// settings is Settings plus the mark of the config's token, which is set
// while the token it gives is "" for a pause: the outbox loop keeps the
// mark of each flush's token, so that a 401 pauses that token, never one
// a relink brought in meanwhile.
func (d *Daemon) settings() (server, token, mark string) {
	cfg, err := config.Load()
	if err != nil {
		return "", "", ""
	}
	token, err = cfg.TokenValue()
	if err != nil {
		return "", "", ""
	}
	mark = tokenDigest(token)
	d.mu.Lock()
	paused := mark != "" && mark == d.rejected
	d.mu.Unlock()
	if paused {
		return cfg.ServerOrDefault(), "", mark
	}
	return cfg.ServerOrDefault(), token, mark
}

// reject pauses sending with the token marked mark.
func (d *Daemon) reject(mark string) {
	if mark == "" {
		return
	}
	d.mu.Lock()
	first := d.rejected != mark
	d.rejected = mark
	d.mu.Unlock()
	if first {
		logx.Warnf("%s; sending saved items is paused until then, or until the event stream connects with this token again", hint.RejectedToken())
	}
}

// accepted ends the pause when the server took the paused token again:
// the event stream connected with it, so the 401 was only for a moment.
// Another token leaves the pause alone.
func (d *Daemon) accepted(mark string) {
	if mark == "" {
		return
	}
	d.mu.Lock()
	resumed := d.rejected == mark
	if resumed {
		d.rejected = ""
	}
	d.mu.Unlock()
	if resumed {
		logx.Infof("the server accepts this computer's token again; sending saved items resumes")
		select {
		case d.accountWake <- struct{}{}:
		default:
		}
	}
}

// flushed records a flush for status, and pauses on a refused token: the
// one marked mark, which the flush sent.
func (d *Daemon) flushed(r outbox.FlushResult, next time.Time, mark string) {
	d.mu.Lock()
	d.lastError = r.Stopped
	d.nextTry = time.Time{}
	if r.Waiting > 0 {
		d.nextTry = next
	}
	d.mu.Unlock()
	if r.TokenRejected {
		d.reject(mark)
	}
}

func (d *Daemon) tested() {
	d.mu.Lock()
	d.lastTest = time.Now()
	d.mu.Unlock()
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// Status is status.get's answer. A secret shows only as set or not set.
func (d *Daemon) Status() control.Status {
	d.mu.Lock()
	cfg, cfgErr, rejected := d.cfg, d.cfgErr, d.rejected
	lastTest, nextTry, lastError := d.lastTest, d.nextTry, d.lastError
	d.mu.Unlock()
	token, _ := cfg.TokenValue()
	paused := rejected != "" && rejected == tokenDigest(token)
	st := control.Status{
		Daemon: control.Running, Version: d.o.Version, RunID: d.runID, PID: os.Getpid(), Executable: d.o.Executable,
		StartedAt: stamp(d.started), Config: problem.ConfigFile(), StateDir: state.Dir(), Socket: d.o.Socket,
		Server: api.Shown(cfg.ServerOrDefault()), Token: control.PresenceOf(token),
		Listener: control.Part{Name: ListenerName, State: StateStarting},
		Printers: []control.Part{}, Problems: problem.ForConfig(cfg, cfgErr),
	}
	for _, p := range d.sup.States() {
		switch p.Name {
		case ListenerName:
			st.Listener = p
		default:
			if strings.HasPrefix(p.Name, "printer/") {
				st.Printers = append(st.Printers, p)
			}
		}
	}
	st.Listener.LastTest = stamp(lastTest)
	st.Outbox = control.OutboxStatus{Waiting: d.o.Store.Count(), Rejected: len(d.o.Store.RejectedFiles())}
	if st.Outbox.Waiting > 0 {
		st.Outbox.NextTry, st.Outbox.LastError = stamp(nextTry), lastError
	}
	if paused {
		st.Outbox.LastError = "sending is paused: the server rejected this computer's token"
		st.Problems = append(st.Problems, problem.Rejected())
	}
	if st.Outbox.Waiting >= d.o.Store.MaxItems {
		st.Problems = append(st.Problems, problem.Full(st.Outbox.Waiting, d.o.Store.MaxItems))
	}
	st.Update = update.StatusOf(cfg, d.o.Version)
	if p, ok := update.ProblemOf(st.Update); ok {
		st.Problems = append(st.Problems, p)
	}
	st.Reports = d.reportsStatus(cfg)
	return st
}
