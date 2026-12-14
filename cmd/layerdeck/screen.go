package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/link"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/screen"
	"github.com/layerdeck/cli/internal/status"
	"github.com/layerdeck/cli/internal/style"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

// interactive says whether layerdeck with no command may take the
// terminal for the status screen: stdin and stdout are a terminal, and
// TERM is not dumb. Tests replace it.
var interactive = func(stdout io.Writer) bool {
	out, ok := stdout.(*os.File)
	return ok && launch.IsTerminal(out) && launch.IsTerminal(os.Stdin) && os.Getenv("TERM") != "dumb"
}

// showScreen runs the screen; tests replace it.
var showScreen = screen.Run

// runScreen is layerdeck with no command: the status and settings screen
// in a terminal, else the overview as plain text (status's). It exits 0
// either way, unless the screen itself fails: a slicer line that lost its
// path still never fails the slice.
func runScreen(stdout, stderr io.Writer) int {
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	store := printhook.ReadStore(client)
	opts := status.Options{Dial: netx.Dial(), Socket: control.Path(), Store: store, Version: version.Version,
		Exe: hint.Program(), Service: serviceStatus, Log: printhook.LogPath()}
	if !interactive(stdout) {
		fmt.Fprint(stdout, status.Text(status.Collect(context.Background(), opts)))
		return 0
	}
	d := screenDeps(opts, store)
	if err := showScreen(d, style.For(stdout, os.Getenv).HasColor()); err != nil {
		lines(stderr).Error("layerdeck: ", fmt.Sprintf("the status screen stopped (%v)", err), out.Try("See the same report with", hint.Command("status")))
		return 1
	}
	return 0
}

// screenDeps is the screen's view of this computer: the daemon over the
// control socket, the config, the outbox and the history in the state
// folder.
func screenDeps(opts status.Options, store *outbox.Store) screen.Deps {
	call := func(f func(context.Context, netx.DialFunc, string, time.Duration) error) func(context.Context) error {
		return func(ctx context.Context) error { return f(ctx, netx.Dial(), control.Path(), control.CallTimeout) }
	}
	refresher := &me.Refresher{Client: api.NewClient("layerdeck/"+version.Version, netx.Dial())}
	return screen.Deps{
		Status: func(ctx context.Context) control.Status { return status.Collect(ctx, opts) },
		Account: func() (me.Account, bool) {
			server, token := linkedAs()
			a, _, ok := me.Cached(server, token)
			return a, ok
		},
		RefreshAccount: func(ctx context.Context) bool {
			server, token := linkedAs()
			return refresher.Refresh(ctx, server, token)
		},
		LookReleases: func(ctx context.Context) (update.Looks, bool) {
			cfg, err := config.LoadReadOnly()
			if err != nil {
				return update.Looks{}, false
			}
			l := update.Look(ctx, cfg, updateSource, timeNow)
			if err := update.Keep(l); err != nil {
				logx.Warnf("could not save %s (%v)", update.LooksPath(), err)
			}
			return l, true
		},
		Config:        config.LoadReadOnly,
		ReadOnly:      config.ReadOnly,
		Update:        config.Update,
		Reload:        call(control.Reload),
		Poke:          call(control.Poke),
		Flush:         func(ctx context.Context) string { return flushHere(ctx, store) },
		History:       history.Read,
		Outbox:        func() []screen.Item { return outboxItems(store) },
		NotSent:       store.NotSent,
		Requeue:       store.Requeue,
		ClearRejected: store.ClearRejected,
		Command:       hint.Command,
		Argv:          hint.Argv,
		Open:          link.OpenBrowser,
		GOOS:          runtime.GOOS,
		Version:       version.Version,
	}
}

// linkedAs is the server and the token this computer is linked with;
// the token is "" when there is none or it cannot be read.
func linkedAs() (server, token string) {
	cfg, err := config.LoadReadOnly()
	if err != nil {
		return cfg.ServerOrDefault(), ""
	}
	token, _ = cfg.TokenValue()
	return cfg.ServerOrDefault(), token
}

// flushHere sends the outbox from this process, as layerdeck outbox flush
// does, and says what happened.
func flushHere(ctx context.Context, store *outbox.Store) string {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Sprintf("Nothing was sent: %v.", err)
	}
	token, err := cfg.TokenValue()
	switch {
	case err != nil:
		return fmt.Sprintf("Nothing was sent: %v.", err)
	case token == "":
		return "Nothing was sent: " + hint.NotLinked() + "."
	}
	r := store.Flush(ctx, outbox.FlushOptions{Server: cfg.ServerOrDefault(), Token: token, Wait: 30 * time.Second})
	text := fmt.Sprintf("Sent %d, refused %d, %d still waiting.", len(r.Sent), len(r.Rejected), r.Waiting)
	if r.Stopped != "" {
		text += " " + strings.ToUpper(r.Stopped[:1]) + r.Stopped[1:] + "."
	}
	return text
}

// outboxItems is every waiting item, then every refused one.
func outboxItems(store *outbox.Store) []screen.Item {
	var out []screen.Item
	add := func(files []string, refused bool) {
		for _, f := range files {
			it := screen.Item{Name: filepath.Base(f), What: filepath.Base(f), Refused: refused}
			item, err := outbox.ReadItem(f)
			if err != nil {
				it.LastError = "it cannot be read as an outbox item"
				out = append(out, it)
				continue
			}
			it.Kind, it.Created, it.Tries, it.LastError = item.Kind, item.CreatedAt, item.Attempts, item.LastError
			if item.Label != "" {
				it.What = item.Label
			}
			if refused && item.Rejected != nil {
				it.LastError = fmt.Sprintf("the server refused it (%d)", item.Rejected.Status)
			}
			out = append(out, it)
		}
	}
	add(store.Files(), false)
	add(store.RejectedFiles(), true)
	return out
}
