// Package me is the linked account as the server names it
// (GET /v1/bridge/me): its email and the workspace the token belongs to.
// The status screen's Overview and layerdeck init show it. The answer is
// kept in account.json in the state folder, for the server and token it
// was read with, so the screen shows it at once and asks again at most
// every Every.
package me

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
	"github.com/layerdeck/cli/internal/termsafe"
)

// Path is the route.
const Path = "/v1/bridge/me"

// Every is how often the account is read again at most.
const Every = 10 * time.Minute

// cacheName is the cache in the state folder.
const cacheName = "account.json"

// Account is GET /v1/bridge/me's answer.
type Account struct {
	Email     string `json:"email"`
	Workspace struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
}

// Text is the account in one line: "maker@example.com · workspace
// Workshop". It is made safe for a terminal again (termsafe.Text): a
// cache written by an older version may hold the server's text as it came.
func (a Account) Text() string {
	email, name := termsafe.Text(a.Email), termsafe.Text(a.Workspace.Name)
	if name == "" {
		return email
	}
	return email + " · workspace " + name
}

// Rejected says the server refused the token (401).
func Rejected(err error) bool {
	var he *api.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusUnauthorized
}

// Gone says the server no longer knows the token's account (404): it left
// the workspace, or the workspace was deleted.
func Gone(err error) bool {
	var he *api.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusNotFound
}

// Fetch reads the account with token. The email and the workspace are
// made safe for a terminal (termsafe.Text) before they are returned.
func Fetch(ctx context.Context, c *api.Client, server, token string) (Account, error) {
	if token == "" {
		return Account{}, errors.New("this computer is not linked")
	}
	ctx, cancel := context.WithTimeout(ctx, api.Timeout)
	defer cancel()
	raw, err := c.GetRaw(ctx, server, Path, token)
	if err != nil {
		return Account{}, err
	}
	var a Account
	if err := json.Unmarshal(raw, &a); err != nil {
		return Account{}, fmt.Errorf("the server's answer to %s names no account", Path)
	}
	// The server's text reaches a terminal: no control or format
	// characters, before it is kept or shown.
	a.Email, a.Workspace.ID, a.Workspace.Name = termsafe.Text(a.Email), termsafe.Text(a.Workspace.ID), termsafe.Text(a.Workspace.Name)
	if a.Email == "" {
		return Account{}, fmt.Errorf("the server's answer to %s names no account", Path)
	}
	return a, nil
}

// CachePath is the cache in the state folder.
func CachePath() string { return filepath.Join(state.Dir(), cacheName) }

// cache is the file: the account, when it was read, and for which server
// and token (a hash of both: never the token).
type cache struct {
	Key     string    `json:"key"`
	At      time.Time `json:"at"`
	Account Account   `json:"account"`
}

// key names a server and a token without holding the token.
func key(server, token string) string {
	sum := sha256.Sum256([]byte(api.Shown(server) + "\x00" + token))
	return hex.EncodeToString(sum[:8])
}

// Save keeps a for server and token, read at at.
func Save(server, token string, a Account, at time.Time) error {
	if _, err := state.Ensure(); err != nil {
		return err
	}
	raw, err := json.Marshal(cache{Key: key(server, token), At: at.UTC(), Account: a})
	if err != nil {
		return err
	}
	return fsx.WriteAtomic(CachePath(), append(raw, '\n'))
}

// Cached is the account kept for server and token, and when it was read.
func Cached(server, token string) (Account, time.Time, bool) {
	if token == "" {
		return Account{}, time.Time{}, false
	}
	raw, err := os.ReadFile(CachePath())
	if err != nil {
		return Account{}, time.Time{}, false
	}
	var c cache
	if json.Unmarshal(raw, &c) != nil || c.Key != key(server, token) || c.Account.Email == "" {
		return Account{}, time.Time{}, false
	}
	return c.Account, c.At, true
}

// Refresher reads the account again when the cache is older than Every,
// and tries at most once per Every whatever the answer: a server that is
// down is not asked every few seconds. It is safe to call from several
// goroutines; a call while another runs does nothing.
type Refresher struct {
	Client *api.Client
	Now    func() time.Time

	mu      sync.Mutex
	running bool
	tried   map[string]time.Time
}

// Refresh reads and saves the account for server and token, unless the
// cache or the last try is younger than Every. It says whether it asked.
func (r *Refresher) Refresh(ctx context.Context, server, token string) bool {
	if token == "" {
		return false
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	k := key(server, token)
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return false
	}
	if last, ok := r.tried[k]; ok && now().Sub(last) < Every {
		r.mu.Unlock()
		return false
	}
	if _, at, ok := Cached(server, token); ok && now().Sub(at) < Every {
		r.mu.Unlock()
		return false
	}
	if r.tried == nil {
		r.tried = map[string]time.Time{}
	}
	r.tried[k] = now()
	r.running = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.running = false
		r.mu.Unlock()
	}()
	a, err := Fetch(ctx, r.Client, server, token)
	if err != nil {
		return true
	}
	_ = Save(server, token, a, now()) // a cache that cannot be written is read again next time
	return true
}
