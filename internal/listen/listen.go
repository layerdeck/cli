// Package listen holds the account's event stream open: it answers the
// website's Test button, says once when a newer version is out, tells the
// website how this process was started and how many items wait, and runs
// the outbox loop beside it (listen_events in layerdeck_print.py 1.6.12,
// and the Layerdeck server's bridge events contract).
package listen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/version"
)

const (
	firstBackoff = 5 * time.Second
	maxBackoff   = 300 * time.Second
	labelMax     = 64
)

var errNotLinked = errors.New("not linked")

// tokenError is a token_file that exists but cannot be read.
type tokenError struct{ err error }

func (e *tokenError) Error() string {
	return e.err.Error() + ". Let this user read it, or point token_file in " + config.Path() +
		" at a file it can read (trying again every few minutes)"
}

func (e *tokenError) Unwrap() error { return e.err }

// errOutboxChanged ends a session so the next connect says the new count.
var errOutboxChanged = errors.New("saved items changed")

// The stream's states, as OnState hears them.
const (
	StateConnecting    = "connecting"
	StateConnected     = "connected"
	StateRetrying      = "retrying"
	StateNotLinked     = "not_linked"
	StateTokenRejected = "token_rejected"
	StateConfigError   = "config_error"
	StateServerInvalid = "server_invalid"
)

func (l *Listener) state(name, detail string) {
	if l.OnState != nil {
		l.OnState(name, detail)
	}
}

// Listener runs the stream.
type Listener struct {
	Client  *api.Client
	Store   *outbox.Store
	Script  string // how this client names itself: "layerdeck"
	Version string
	Stderr  io.Writer
	OnTest  func() // called after each answered test; nil for none
	// OnClient, when set, hears the client id each hello gives.
	OnClient func(id string)
	// OnRelease, when set, hears the release event: a newer signed release
	// is out on channel. It is a hint only: what is installed always comes
	// from the signed manifest the client reads itself.
	OnRelease func(channel, version string)
	// OnUpdate, when set, hears the update event: the website asks this
	// computer to update now, under requestID. The event names no version,
	// address or command, and none is ever taken from it.
	OnUpdate func(requestID string)
	// OnState, when set, hears each change of the stream's state (a State*
	// name) with a detail a person can read. The daemon shows it.
	OnState func(state, detail string)
	// Silence: a stream with no line, not even a ping, for this long is
	// dead. The server pings every 20 s.
	Silence time.Duration
	// Wait sleeps d between connections; false means stop.
	Wait func(ctx context.Context, d time.Duration) bool
	// Launch is launch.Current unless a test swaps it.
	Launch func() launch.Info
	// Loop carries the outbox loop's timings; Run sets Settings and Wake.
	Loop outbox.LoopOptions
}

// New is a Listener with the Python script's timings.
func New(client *api.Client, store *outbox.Store, script, ver string, stderr io.Writer) *Listener {
	return &Listener{Client: client, Store: store, Script: script, Version: ver, Stderr: stderr,
		Silence: 60 * time.Second, Wait: sleep, Launch: launch.Current}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// capped is s[:64] as Python cuts it: by characters.
func capped(s string) string {
	if r := []rune(s); len(r) > labelMax {
		return string(r[:labelMax])
	}
	return s
}

// OS is the system name the stream sends for goos: linux, macos or
// windows, and any other GOOS as it is.
func OS(goos string) string {
	if goos == "darwin" {
		return "macos"
	}
	return goos
}

// Query is the stream's query in listen_events' order, encoded as
// urllib.parse.urlencode does: script, version, host, then os (see OS) and
// arch (a GOARCH such as amd64 or arm64), which the Python scripts never
// sent and a server that does not know them ignores, then the launch info,
// and outbox only when items wait.
func Query(script, ver, host, osName, arch string, info launch.Info, waiting int) string {
	pairs := [][2]string{
		{"script", capped(script)}, {"version", capped(ver)}, {"host", capped(host)},
		{"os", osName}, {"arch", arch},
		{"command", info.Command}, {"runner", info.Runner}, {"pid", strconv.Itoa(info.PID)}, {"started_at", info.StartedAt},
	}
	if waiting > 0 {
		pairs = append(pairs, [2]string{"outbox", strconv.Itoa(waiting)})
	}
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = url.QueryEscape(p[0]) + "=" + url.QueryEscape(p[1])
	}
	return strings.Join(parts, "&")
}

func (l *Listener) userAgent() string { return l.Script + "/" + l.Version }

// settings is the background flusher's server and token, read afresh. A
// config that cannot be read gives none: the flush then sends nothing,
// rather than to the default server.
func settings() (server, token string) {
	cfg, err := config.Load()
	if err != nil {
		return "", ""
	}
	token, _ = cfg.TokenValue()
	return cfg.ServerOrDefault(), token
}

// sayOnce prints message unless it is the one said last (_say_once).
func (l *Listener) sayOnce(message string, said *string) {
	if message != *said {
		fmt.Fprintln(l.Stderr, message)
		logx.Warnf("%s", message)
		*said = message
	}
}

// Run holds the stream open until ctx ends, with the outbox loop beside
// it: what `layerdeck listen` runs. It never fails; see Stream.
func (l *Listener) Run(ctx context.Context) {
	wake := make(chan struct{}, 1)
	loopCtx, stopLoop := context.WithCancel(ctx)
	opts := l.Loop
	opts.Settings, opts.Wake = settings, wake
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Store.Loop(loopCtx, opts)
	}()
	defer func() { // return only when no flush is still running
		stopLoop()
		<-done
	}()
	l.Stream(ctx, wake)
}

// Stream holds the event stream open until ctx ends, without an outbox
// loop: the daemon runs its own. Each hello signals wake (nil for none),
// so what was saved while the stream was down goes out. It never fails: a
// dead network means try again, with a backoff from 5 s doubling to 5
// minutes. A missing or rejected token is said once and retried every 5
// minutes with the config read afresh, so relinking needs no restart.
func (l *Listener) Stream(ctx context.Context, wake chan<- struct{}) {
	backoff, announced, said := firstBackoff, "", ""
	for ctx.Err() == nil {
		l.state(StateConnecting, "")
		cfg, err := config.Load()
		var token string
		if err == nil {
			if token, err = cfg.TokenValue(); err != nil {
				err = &tokenError{err}
			} else {
				err = l.session(ctx, cfg.ServerOrDefault(), token, wake, &backoff, &announced)
			}
		}
		if ctx.Err() != nil {
			return
		}
		var he *api.HTTPError
		var insecure *api.InsecureServerError
		var invalid *api.InvalidServerError
		var unreadable *tokenError
		var broken *config.BrokenError
		var newer *config.NewerError
		switch {
		case errors.As(err, &broken), errors.As(err, &newer):
			// Never the fallback's default server: nothing is sent until
			// the config is fixed.
			l.sayOnce(err.Error()+" (nothing is sent, trying again every few minutes)", &said)
			l.state(StateConfigError, err.Error())
			backoff = maxBackoff
		case errors.As(err, &unreadable):
			l.sayOnce(err.Error(), &said)
			l.state(StateConfigError, err.Error())
			backoff = maxBackoff
		case errors.Is(err, errNotLinked):
			l.sayOnce(hint.NotLinked(), &said)
			l.state(StateNotLinked, hint.NotLinked())
			backoff = maxBackoff
		case errors.As(err, &insecure), errors.As(err, &invalid):
			l.sayOnce(err.Error(), &said)
			l.state(StateServerInvalid, err.Error())
			backoff = maxBackoff
		case errors.As(err, &he) && he.Status == http.StatusUnauthorized:
			l.sayOnce(hint.RejectedToken()+" (trying again every few minutes)", &said)
			l.state(StateTokenRejected, hint.RejectedToken())
			backoff = maxBackoff
		case errors.Is(err, errOutboxChanged):
			logx.Infof("saved items changed; reconnecting the event stream to say so")
		case err != nil:
			logx.Infof("event stream lost (%v); reconnecting in %.0f s", err, backoff.Seconds())
			l.state(StateRetrying, fmt.Sprintf("event stream lost (%v). Reconnecting in %.0f s", err, backoff.Seconds()))
		default:
			l.state(StateRetrying, fmt.Sprintf("the event stream ended. Reconnecting in %.0f s", backoff.Seconds()))
		}
		if !l.Wait(ctx, backoff) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// idleReader cancels the stream when no bytes arrive for d.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
	d     time.Duration
}

func (i idleReader) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	if n > 0 {
		i.timer.Reset(i.d)
	}
	return n, err
}

func stringOf(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		return s
	default:
		return fmt.Sprint(s)
	}
}

func (l *Listener) session(ctx context.Context, server, token string, wake chan<- struct{}, backoff *time.Duration, announced *string) error {
	if token == "" {
		return errNotLinked
	}
	if err := api.CheckServer(server); err != nil {
		return err
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	timer := time.AfterFunc(l.Silence, cancel)
	defer timer.Stop()
	waiting := l.Store.Count() // what the scripts page shows as waiting to send
	query := Query(l.Script, l.Version, api.HostLabel(), OS(runtime.GOOS), runtime.GOARCH, l.Launch(), waiting)
	resp, err := l.Client.Stream(sctx, server, "/v1/bridge/events?"+query, token, l.userAgent())
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	clientID := ""
	var result error
	err = api.ReadEvents(idleReader{resp.Body, timer, l.Silence}, true, func(ev api.Event) bool {
		if ctx.Err() != nil {
			return false
		}
		if l.Store.Count() != waiting {
			result = errOutboxChanged
			return false
		}
		payload := api.JSONOrEmpty([]byte(ev.Data))
		switch ev.Name {
		case "hello":
			*backoff = firstBackoff
			l.state(StateConnected, "")
			select { // connected again: send what was saved meanwhile
			case wake <- struct{}{}:
			default:
			}
			clientID = stringOf(payload["client_id"])
			if l.OnClient != nil {
				l.OnClient(clientID)
			}
			logx.Infof("listening for website tests as %s on %s", l.Script, api.HostLabel())
			*announced = l.announce(ctx, payload, *announced)
		case "test":
			if id := stringOf(payload["test_id"]); id != "" {
				l.reply(ctx, server, token, id, clientID)
				if l.OnTest != nil {
					l.OnTest()
				}
			}
		case "release":
			channel, ver := stringOf(payload["channel"]), stringOf(payload["version"])
			if l.OnRelease != nil && channel != "" && ver != "" {
				l.OnRelease(channel, ver)
			}
		case "update":
			if l.OnUpdate != nil {
				l.OnUpdate(stringOf(payload["request_id"]))
			}
		}
		// Any other event name is ignored: a newer server's event never
		// stops an older client.
		return true
	})
	if result != nil {
		return result
	}
	return err
}

// announce says once per version when versions.json lists a newer one.
// The binary is never downloaded or replaced here.
func (l *Listener) announce(ctx context.Context, hello map[string]any, announced string) string {
	versionsURL, _ := hello["versions_url"].(string)
	if versionsURL == "" {
		return announced
	}
	data, err := l.Client.GetJSON(ctx, versionsURL, l.userAgent(), 1<<16)
	if err != nil {
		logx.Infof("could not check for a newer version: %v", err)
		return announced
	}
	scripts, _ := data["scripts"].(map[string]any)
	entry, _ := scripts[l.Script].(map[string]any)
	latest, _ := entry["version"].(string)
	if latest == "" || !version.Newer(latest, l.Version) || latest == announced {
		return announced
	}
	where, _ := hello["downloads_url"].(string)
	if where == "" {
		where = versionsURL
	}
	fmt.Fprintf(l.Stderr, "%s %s is available (you have %s): %s\n", l.Script, latest, l.Version, where)
	fmt.Fprintf(l.Stderr, "  check the download before you use it: %s\n", checkAdvice)
	logx.Warnf("%s %s is available (running %s): %s", l.Script, latest, l.Version, where)
	return latest
}

// checkAdvice is the second line of the update notice. Python's
// verify_hint names its verify command; this binary answers "verify" with
// "not in this pre-release yet", so until it exists the line says how to
// check a download by hand.
const checkAdvice = "compare its SHA-256 with SHA256SUMS on the release page"

func (l *Listener) reply(ctx context.Context, server, token, testID, clientID string) {
	_, _, err := l.Client.Do(ctx, http.MethodPost, server, "/v1/bridge/tests/"+api.QuoteSegment(testID)+"/reply",
		map[string]any{"client_id": clientID, "script": l.Script, "version": l.Version, "host": api.HostLabel()}, token)
	if err != nil {
		logx.Infof("could not answer test %s: %v", testID, err)
		return
	}
	logx.Infof("answered website test %s", testID)
}
