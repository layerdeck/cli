package setup

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/link"
	"github.com/layerdeck/cli/internal/me"
	"github.com/layerdeck/cli/internal/termsafe"
)

// State is every choice init has made so far, and what it found. Both
// front-ends fill it step by step; Apply carries it out.
type State struct {
	Cfg      config.Config
	CfgErr   error
	ReadOnly string
	// Skip marks the steps skipped, by StepAccount … StepUpdates.
	Skip       [StepApply]bool
	Account    AccountState
	Printers   PrintersState
	Background BackgroundState
	Slicers    []Slicer
	Updates    UpdatesState
}

// AccountState is the link: the server, whether a token is set, and what
// the server said about it.
type AccountState struct {
	Server   string
	TokenSet bool
	// TokenErr is why the token cannot be read (a token_file).
	TokenErr string
	Checked  bool
	Me       *me.Account
	Rejected bool
	// Gone: the server no longer knows the token's account (404: it left
	// the workspace?). It is linked again, as a rejected token is.
	Gone bool
	// Err is why the account could not be checked (the network).
	Err string
}

// Problem is why the token is not taken any more, for a rejected one.
func (a AccountState) Problem() string {
	if a.Gone {
		return "The server no longer knows this computer's account (it left the workspace, or the workspace is gone)."
	}
	return "The server rejected this computer's token (revoked?)."
}

// Linked says whether the server accepted the token.
func (a AccountState) Linked() bool { return a.Me != nil }

// BackgroundState is the service: how it stands, and what to do.
type BackgroundState struct {
	Status  control.Service
	Install bool
	Linger  bool
}

// UpdatesState is auto-update, the channel, crash reports and whether the
// website can start an update (Remote). KeepAuto, KeepChannel,
// KeepCrashes and KeepRemote leave the config's value as it is (headless,
// without the flag).
type UpdatesState struct {
	Auto        bool
	Channel     string
	Crashes     bool
	Remote      bool
	KeepAuto    bool
	KeepChannel bool
	KeepCrashes bool
	KeepRemote  bool
}

// Load is the state as the config stands: every step starts from the
// current settings. Auto-update is preselected on unless the config says
// otherwise, crash reports on unless it says off (headless keeps the config's value unless a flag names it).
func Load(d Deps) State {
	var st State
	st.Cfg, st.CfgErr = d.Config()
	st.ReadOnly = d.ReadOnly()
	st.Account.Server = st.Cfg.ServerOrDefault()
	token, err := st.Cfg.TokenValue()
	st.Account.TokenSet = token != ""
	if err != nil {
		st.Account.TokenErr = err.Error()
	}
	// Crash reports are on unless the config already has them off.
	st.Updates = UpdatesState{Auto: true, Channel: "stable", Crashes: st.Cfg.CrashReportsOn(), Remote: st.Cfg.RemoteUpdateOn()}
	if st.Cfg.AutoUpdate != nil {
		st.Updates.Auto = *st.Cfg.AutoUpdate
	}
	if st.Cfg.UpdateChannel != "" {
		st.Updates.Channel = st.Cfg.UpdateChannel
	}
	st.Background = BackgroundState{Install: true, Linger: d.GOOS == "linux"}
	return st
}

// token is the config's token, "" when there is none or it cannot be
// read.
func (st State) token() string {
	t, _ := st.Cfg.TokenValue()
	return t
}

// Site is the website of the config's server, "" when it is not known.
func (st State) Site() string {
	site := st.Cfg.Site
	if site == "" && api.SameServer(st.Cfg.ServerOrDefault(), config.DefaultServer) {
		site = "https://www.layerdeck.net"
	}
	return strings.TrimRight(site, "/")
}

// sitePage is a page of the website, or a sentence naming it when the
// website is not known.
func (st State) sitePage(path, what string) string {
	if site := st.Site(); site != "" {
		return site + path
	}
	return "the " + what + " page of your Layerdeck website"
}

// CheckAccount asks the server whose token this computer holds.
func CheckAccount(ctx context.Context, d Deps, st State) AccountState {
	a := st.Account
	a.Checked, a.Me, a.Rejected, a.Gone, a.Err = true, nil, false, false, ""
	token := st.token()
	if token == "" {
		return a
	}
	got, err := d.Account(ctx, st.Cfg.ServerOrDefault(), token)
	switch {
	case me.Rejected(err):
		a.Rejected = true
	case me.Gone(err):
		a.Rejected, a.Gone = true, true
	case err != nil:
		a.Err = reason(err)
	default:
		a.Me = &got
	}
	return a
}

// reason is an error as a person reads it: an HTTP status says what the
// server answered.
func reason(err error) string {
	var he *api.HTTPError
	if errors.As(err, &he) {
		if he.Status >= http.StatusInternalServerError {
			return fmt.Sprintf("the server answered %d. Try again in a few minutes", he.Status)
		}
		return fmt.Sprintf("the server answered %d", he.Status)
	}
	return err.Error()
}

// canTakeToken says why a token claimed now could not be kept, "" when
// it can: a read-only config takes one only through token_file.
func (st State) canTakeToken(command func(...string) string) string {
	if st.ReadOnly != "" && st.Cfg.TokenFile == "" {
		return fmt.Sprintf("The config is read-only (%s), so it cannot take a token. Add %s to it, naming a file this user can write, then run: %s",
			st.ReadOnly, config.Line("token_file", "FILE"), command("init"))
	}
	if err := config.CheckTokenFile(st.Cfg); err != nil {
		return err.Error()
	}
	return ""
}

// shownLink refuses a link whose code or page would carry terminal
// control or format characters to the screen: the server's text is shown,
// drawn as a QR code and opened in a browser as it is, so it is refused
// rather than changed.
func shownLink(p config.PendingLink, url string) error {
	if termsafe.Text(p.Code) != p.Code || termsafe.Clean(url) != url {
		return errors.New("the server's link code or page holds characters a terminal would act on")
	}
	return nil
}

var (
	errInvalidLinkToken = errors.New("setup token is malformed")
	errExpiredLinkToken = errors.New("setup token expired or already used")
)

// claimLinkToken exchanges d.LinkToken ("<code>.<claim_secret>") once for a
// script token via d.Claim. It never echoes the token in errors.
func claimLinkToken(ctx context.Context, d Deps, base config.Config, server string) (string, error) {
	code, secret, ok := link.ParseLinkToken(d.LinkToken)
	if !ok {
		return "", errInvalidLinkToken
	}
	cfg := base
	cfg.PendingLink = nil
	if server != "" {
		cfg.Server = server
	}
	if d.Site != "" && cfg.Site == "" {
		link.RememberSite(&cfg, d.Site)
	}
	p := config.PendingLink{Code: code, ClaimSecret: secret, Server: cfg.ServerOrDefault()}
	tok, err := d.Claim(ctx, &cfg, p)
	var he *api.HTTPError
	if errors.As(err, &he) && (he.Status == http.StatusNotFound || he.Status == http.StatusGone) {
		return "", errExpiredLinkToken
	}
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", errExpiredLinkToken
	}
	return tok, nil
}
