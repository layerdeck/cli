package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/addrbook"
	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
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

// historyName is the local history's file in the state folder (part 3d).
const historyName = "history.jsonl"

// runUnlink is layerdeck unlink.
func runUnlink(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		if args[0] == "-h" || args[0] == "--help" {
			fmt.Fprint(stdout, unlinkUsage)
			return 0
		}
		fmt.Fprintf(stderr, "layerdeck unlink: unknown argument %q\n%s", args[0], unlinkUsage)
		return 2
	}
	logx.Setup(printhook.LogPath())
	defer logx.Close()
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck unlink: %v; nothing was changed\n", err)
		return 1
	}
	token, err := cfg.TokenValue()
	if err != nil {
		fmt.Fprintf(stderr, "layerdeck unlink: %v; nothing was changed\n", err)
		return 1
	}
	ok := true
	server := api.Shown(cfg.ServerOrDefault())
	if token == "" {
		fmt.Fprintln(stdout, "this computer has no token, so there is none to revoke")
	} else if err := revokeToken(ctx, cfg.ServerOrDefault(), token); err != nil {
		ok = false
		fmt.Fprintf(stderr, "could not revoke this computer's token on %s (%v); it stays valid there until you revoke it on the website: %s\n",
			server, err, revokePage(cfg))
		logx.Warnf("unlink: the token could not be revoked on %s (%v); it is removed here only", server, err)
	} else {
		fmt.Fprintf(stdout, "revoked this computer's token on %s\n", server)
		logx.Infof("unlink: revoked this computer's token on %s", server)
	}
	if !forgetToken(stdout, stderr) {
		ok = false
	}
	if !clearState(stdout, stderr) {
		ok = false
	}
	tellDaemonReload()
	fmt.Fprintf(stdout, "link this computer again with: %s\n", hint.Command("link"))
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
func forgetToken(stdout, stderr io.Writer) bool {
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
			fmt.Fprintf(stderr, "%v; remove the line %q from it by hand\n", ro, "token")
			return false
		}
	case err != nil:
		fmt.Fprintf(stderr, "could not remove the token from the config (%v); remove the line %q from %s by hand\n", err, "token", config.Path())
		return false
	}
	if tokenFile == "" {
		fmt.Fprintln(stdout, "removed the token from the config")
		return true
	}
	path := config.SecretPath(tokenFile)
	if err := config.CheckTokenFile(config.Config{TokenFile: tokenFile}); err != nil {
		fmt.Fprintf(stderr, "%v; empty %s yourself\n", err, path)
		return false
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "could not remove the token file %s (%v); remove it yourself\n", path, err)
		return false
	}
	fmt.Fprintf(stdout, "removed the token file %s\n", path)
	return true
}

// clearState clears the state folder of what belongs to the account: every
// saved item, waiting or rejected, whatever its server; this config's
// pending link; the local history; the learned printer addresses. Python's
// outbox, when it is this one too, is left as it is.
func clearState(stdout, stderr io.Writer) bool {
	lock, err := state.LockQueue(2 * time.Second)
	if err != nil {
		fmt.Fprintf(stderr, "could not clear the saved items in %s (%v); clear them with: %s\n",
			state.OutboxDir(), err, hint.Command("outbox", "clear", "--other-servers"))
		return false
	}
	defer func() { _ = lock.Unlock() }()
	dropped, err := state.Clear(lock, state.ClearOptions{
		Owns:   func(string) bool { return true },
		Config: config.Path(),
		Keep:   []string{outbox.PythonDir(config.PythonPath())},
	})
	if err != nil {
		fmt.Fprintf(stderr, "could not clear the saved items in %s (%v)\n", state.OutboxDir(), err)
		return false
	}
	ok := true
	for _, path := range []string{filepath.Join(state.Dir(), historyName), addrbook.Path()} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "could not remove %s (%v); remove it yourself\n", path, err)
			ok = false
		}
	}
	fmt.Fprintf(stdout, "cleared the state folder %s: %d saved items, the local history and the learned printer addresses\n", state.Dir(), dropped)
	logx.Infof("unlink: cleared %s (%d saved items)", state.Dir(), dropped)
	return ok
}
