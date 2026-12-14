package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/history"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/out"
	"github.com/layerdeck/cli/internal/outbox"
	"github.com/layerdeck/cli/internal/printhook"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

const unlinkUsage = `usage: layerdeck unlink

Unlinks this computer from its Layerdeck account: revokes its token on the
server, removes the token from the config (or the token_file), and clears
the state folder: the saved items waiting to be sent, the local history
and the learned printer addresses. A running daemon stops sending at once.
The printers' own settings stay in the config. When the server cannot be
reached, the computer is still unlinked here, and the token stays valid on
the server until it is revoked on the website. Exit 0 when all of it was
done, 1 otherwise.
`

// runUnlink is layerdeck unlink.
func runUnlink(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(stdout, unlinkUsage)
			return 0
		}
		usageError(stderr, "layerdeck unlink: ", fmt.Sprintf("unknown argument %q", args[0]), unlinkUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	o, e := lines(stdout), lines(stderr)
	cfg, err := config.Load()
	if err != nil {
		e.Error("layerdeck unlink: ", err.Error()+". Nothing was changed", out.Fix{})
		return 1
	}
	token, err := cfg.TokenValue()
	if err != nil {
		e.Error("layerdeck unlink: ", err.Error()+". Nothing was changed", out.Fix{})
		return 1
	}
	ok := true
	server := api.Shown(cfg.ServerOrDefault())
	if token == "" {
		o.Info("this computer has no token, so there is none to revoke")
	} else if err := revokeToken(ctx, cfg.ServerOrDefault(), token); err != nil {
		ok = false
		e.Fail(fmt.Sprintf("could not revoke this computer's token on %s (%v). It stays valid there until you revoke it on the website: %s",
			server, err, revokePage(cfg)))
		logx.Warnf("unlink: the token could not be revoked on %s (%v); it is removed here only", server, err)
	} else {
		o.Success("revoked this computer's token on " + server)
		logx.Infof("unlink: revoked this computer's token on %s", server)
	}
	if !forgetToken(o, e) {
		ok = false
	}
	if !clearState(o, e) {
		ok = false
	}
	tellDaemonReload()
	o.Hint("link this computer again with: " + hint.Command("link"))
	if ok {
		return 0
	}
	return 1
}

// revokeToken is DELETE /v1/bridge/token with the token. A token the
// server no longer takes (401) is revoked already.
func revokeToken(ctx context.Context, server, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := api.NewClient("layerdeck/"+version.Version, netx.Dial())
	_, _, err := client.Do(ctx, http.MethodDelete, server, "/v1/bridge/token", nil, token)
	var he *api.HTTPError
	if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		return nil
	}
	return err
}

// revokePage is where a person revokes a computer's token on the website.
func revokePage(cfg config.Config) string {
	site, err := update.Site(cfg)
	if err != nil {
		return "Workshop, then Scripts"
	}
	return strings.TrimRight(site, "/") + "/workshop/scripts"
}

// forgetToken removes the token and any pending link from the config, and
// the token_file when it is this user's to remove.
func forgetToken(o, e *out.Out) bool {
	var tokenFile string
	err := config.Update(func(c *config.Config) (bool, error) {
		changed := c.Token != "" || c.PendingLink != nil
		c.Token, c.PendingLink, tokenFile = "", nil, c.TokenFile
		return changed, nil
	})
	var ro *config.ReadOnlyError
	switch {
	case errors.As(err, &ro):
		cfg, _ := config.LoadReadOnly()
		tokenFile = cfg.TokenFile
		if cfg.Token != "" {
			e.Error("", ro.Error(), out.Fix{Text: fmt.Sprintf("Remove the line %q from it by hand", "token")})
			return false
		}
	case err != nil:
		e.Error("", fmt.Sprintf("could not remove the token from the config (%v)", err),
			out.Fix{Text: fmt.Sprintf("Remove the line %q from %s by hand", "token", config.Path())})
		return false
	}
	if tokenFile == "" {
		o.Success("removed the token from the config")
		return true
	}
	path := config.SecretPath(tokenFile)
	if err := config.CheckTokenFile(config.Config{TokenFile: tokenFile}); err != nil {
		e.Error("", err.Error(), out.Fix{Text: "Empty " + path + " yourself"})
		return false
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.Error("", fmt.Sprintf("could not remove the token file %s (%v)", path, err), out.Fix{Text: "Remove it yourself"})
		return false
	}
	o.Success("removed the token file " + path)
	return true
}

// clearState clears the state folder of what belongs to the account: every
// saved item, waiting or rejected, whatever its server; this config's
// pending link; the local history; the learned printer addresses. Python's
// outbox, when it is this one too, is left as it is.
func clearState(o, e *out.Out) bool {
	lock, err := state.LockQueue(2 * time.Second)
	if err != nil {
		e.Error("", fmt.Sprintf("could not clear the saved items in %s (%v)", state.OutboxDir(), err),
			out.Try("Clear them with", hint.Command("outbox", "clear", "--other-servers")))
		return false
	}
	defer func() { _ = lock.Unlock() }()
	dropped, err := state.Clear(lock, state.ClearOptions{
		Owns:   func(string) bool { return true },
		Config: config.Path(),
		Keep:   []string{outbox.PythonDir(config.PythonPath())},
	})
	if err != nil {
		e.Fail(fmt.Sprintf("could not clear the saved items in %s (%v)", state.OutboxDir(), err))
		return false
	}
	ok := true
	if err := history.Clear(); err != nil {
		e.Error("", fmt.Sprintf("could not remove %s (%v)", history.Path(), err), out.Fix{Text: "Remove it yourself"})
		ok = false
	}
	if err := os.Remove(addrbook.Path()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		e.Error("", fmt.Sprintf("could not remove %s (%v)", addrbook.Path(), err), out.Fix{Text: "Remove it yourself"})
		ok = false
	}
	o.Success(fmt.Sprintf("cleared the state folder %s: %d saved items, the local history and the learned printer addresses", state.Dir(), dropped))
	logx.Infof("unlink: cleared %s (%d saved items)", state.Dir(), dropped)
	return ok
}
