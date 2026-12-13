package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/listen"
	"github.com/layerdeck/cli/internal/problem"
)

func TestAPokeSendsWhatTheHookSaved(t *testing.T) {
	a := newAPI(t, "tok")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	putPrint(t, r.store, a.url(), "slice-1")
	poke(t, r)
	eventually(t, "the print reaching the server", func() bool { return slices.Equal(a.sent(), []string{"tok slice-1"}) })
	st := statusOf(t, r)
	if st.Daemon != control.Running || st.Outbox.Waiting != 0 || len(st.Problems) != 0 || st.RunID != r.d.RunID() {
		t.Errorf("status %+v", st)
	}
}

// The link is revoked on the website: the next send is refused, sending
// pauses (nothing more goes out with that token) and a Problem says to
// relink. Relinking resumes it at once, with no restart.
func TestARefusedTokenPausesSendingUntilARelink(t *testing.T) {
	a := newAPI(t, "tok")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	a.accept("new")
	putPrint(t, r.store, a.url(), "one")
	poke(t, r)
	eventually(t, "the pause", func() bool { return hasProblem(statusOf(t, r), problem.TokenRejected) })

	tries := a.printTries()
	putPrint(t, r.store, a.url(), "two")
	poke(t, r)
	time.Sleep(300 * time.Millisecond)
	if extra := a.printTries() - tries; extra != 0 {
		t.Errorf("%d requests went out while paused", extra)
	}
	if st := statusOf(t, r); st.Outbox.Waiting != 2 || !strings.Contains(st.Outbox.LastError, "paused") {
		t.Errorf("outbox %+v", st.Outbox)
	}

	save(t, config.Config{Server: a.url(), Token: "new"})
	reload(t, r)
	eventually(t, "both prints sent with the new token", func() bool {
		return slices.Equal(a.sent(), []string{"new one", "new two"})
	})
	eventually(t, "the problem gone and the stream back", func() bool {
		st := statusOf(t, r)
		return !hasProblem(st, problem.TokenRejected) && st.Listener.State == listen.StateConnected
	})
}

// A relink while a flush with the old token is under way, read by another
// caller of Settings (a printer watcher) before the old token's 401
// arrives: the 401 pauses the old token, never the new one, and the print
// goes out with the new token.
func TestALate401PausesTheTokenItWasFor(t *testing.T) {
	a := newAPI(t, "old")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "old"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	a.accept("new")
	var once sync.Once
	a.setBeforePrint(func(token string) {
		if token != "old" {
			return
		}
		once.Do(func() {
			save(t, config.Config{Server: a.url(), Token: "new"})
			if _, got := r.d.Settings(); got != "new" {
				t.Errorf("a watcher reads token %q after the relink, want new", got)
			}
		})
	})
	putPrint(t, r.store, a.url(), "one")
	poke(t, r)
	eventually(t, "the old token paused", func() bool {
		r.d.mu.Lock()
		defer r.d.mu.Unlock()
		return r.d.rejected == tokenDigest("old")
	})
	eventually(t, "the print sent with the new token", func() bool { return slices.Equal(a.sent(), []string{"new one"}) })
	if hasProblem(statusOf(t, r), problem.TokenRejected) {
		t.Error("the new token shows as rejected")
	}
}

func TestTheStatusHoldsNoSecret(t *testing.T) {
	const token, code = "tok-SECRET-0001", "code-SECRET-0002"
	a := newAPI(t, token)
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: token,
		Printers: []config.Printer{{Serial: "01P00A000000001", AccessCode: code}}})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })
	st := statusOf(t, r)
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{token, code} {
		if strings.Contains(string(raw), secret) {
			t.Errorf("the status shows %s: %s", secret, raw)
		}
	}
	if st.Token != control.Set {
		t.Errorf("token %q, want set", st.Token)
	}
}

func TestASecondDaemonIsRefused(t *testing.T) {
	ownConfig(t)
	save(t, config.Config{})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	second := New(Options{Socket: r.socket})
	if err := second.Run(context.Background()); !errors.Is(err, control.ErrAlreadyRunning) {
		t.Errorf("the second daemon: %v, want ErrAlreadyRunning", err)
	}
}

// A server that is down is not a refused token: the print waits and is
// retried, nothing is paused, and once the server is back the print goes
// out and the stream reconnects.
func TestAnOutageDoesNotPauseSending(t *testing.T) {
	a := newAPI(t, "tok")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	a.setDown(true)
	a.cutStreams()
	putPrint(t, r.store, a.url(), "one")
	poke(t, r)
	eventually(t, "a failed try and the listener retrying", func() bool {
		return a.printTries() >= 1 && statusOf(t, r).Listener.State == listen.StateRetrying
	})
	st := statusOf(t, r)
	if hasProblem(st, problem.TokenRejected) || st.Outbox.Waiting != 1 || strings.Contains(st.Outbox.LastError, "paused") {
		t.Errorf("status during the outage %+v", st)
	}

	a.setDown(false)
	poke(t, r)
	eventually(t, "the print sent and the stream back", func() bool {
		return slices.Equal(a.sent(), []string{"tok one"}) && a.streamCount() >= 2 &&
			statusOf(t, r).Listener.State == listen.StateConnected
	})
}

// A 401 that was only for a moment (a server restarting, say) pauses
// sending like a revoked token; once the event stream connects again with
// that same token, the server has accepted it, so sending resumes with no
// relink and no restart.
func TestAPauseEndsWhenTheStreamConnectsWithTheSameToken(t *testing.T) {
	a := newAPI(t, "tok")
	ownConfig(t)
	save(t, config.Config{Server: a.url(), Token: "tok"})
	r := start(t, filepath.Join(t.TempDir(), "outbox"), nil)
	eventually(t, "the listener connecting", func() bool { return statusOf(t, r).Listener.State == listen.StateConnected })

	a.accept()
	putPrint(t, r.store, a.url(), "one")
	poke(t, r)
	eventually(t, "the pause", func() bool { return hasProblem(statusOf(t, r), problem.TokenRejected) })

	a.accept("tok")
	a.cutStreams()
	eventually(t, "the print sent with the same token", func() bool { return slices.Equal(a.sent(), []string{"tok one"}) })
	eventually(t, "the problem gone and the stream back", func() bool {
		st := statusOf(t, r)
		return !hasProblem(st, problem.TokenRejected) && st.Listener.State == listen.StateConnected &&
			!strings.Contains(st.Outbox.LastError, "paused")
	})
}

// A stream that connects with another token than the paused one leaves
// the pause alone: only the paused token's own acceptance ends it.
func TestAConnectionWithAnotherTokenKeepsThePause(t *testing.T) {
	d := New(Options{})
	d.reject(tokenDigest("old"))
	d.accepted(tokenDigest("new"))
	d.accepted("")
	if d.rejected != tokenDigest("old") {
		t.Fatal("the pause ended for another token")
	}
	d.accepted(tokenDigest("old"))
	if d.rejected != "" {
		t.Error("the pause did not end for its own token")
	}
}
