// Package link links this computer to a Layerdeck account: the server
// gives a code, the user approves it in a browser where they are signed in,
// and the next claim returns the token.
package link

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/logx"
)

// Linker runs the browser handoff.
type Linker struct {
	Client *api.Client
	// Open opens an address in a browser; OpenBrowser unless a test swaps it.
	Open   func(url string) bool
	Stderr io.Writer
	// PollInterval is the wait between claims under link: 12 a minute
	// stays under the server's claim limiter.
	PollInterval time.Duration
}

// New is a Linker that opens the real browser and polls every 5 seconds.
func New(client *api.Client, stderr io.Writer) *Linker {
	return &Linker{Client: client, Open: OpenBrowser, Stderr: stderr, PollInterval: 5 * time.Second}
}

// RememberSite keeps the website's origin (from a link's verify_url).
func RememberSite(cfg *config.Config, rawURL string) {
	u, err := url.Parse(rawURL)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
		cfg.Site = u.Scheme + "://" + u.Host
	}
}

// ParseLinkToken splits a pre-approved install token ("<code>.<claim_secret>")
// into its 8-character code and 64-character hex claim secret. It never echoes
// the input on failure.
func ParseLinkToken(raw string) (code, secret string, ok bool) {
	raw = strings.TrimSpace(raw)
	code, secret, ok = strings.Cut(raw, ".")
	if !ok || len(code) != 8 || len(secret) != 64 {
		return "", "", false
	}
	code = strings.ToUpper(code)
	for i := 0; i < len(code); i++ {
		c := code[i]
		if (c < '0' || c > '9') && (c < 'A' || c > 'Z') {
			return "", "", false
		}
	}
	secret = strings.ToLower(secret)
	for i := 0; i < len(secret); i++ {
		c := secret[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", "", false
		}
	}
	return code, secret, true
}

// isTerminal is Python's stderr.isatty(): /dev/null is not a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && launch.IsTerminal(f)
}

func (l *Linker) heading(title string) string {
	if isTerminal(l.Stderr) && os.Getenv("TERM") != "" && os.Getenv("TERM") != "dumb" && os.Getenv("NO_COLOR") == "" {
		return "\033[1;36m" + title + "\033[0m"
	}
	return title
}

// Start asks the server for a code, saves it as the pending link, opens the
// approval page, and returns without waiting. With announce (the link
// command), or when no browser opened, it also prints the page and the
// code, to open on any device signed in to the site.
func (l *Linker) Start(ctx context.Context, cfg *config.Config, announce bool) (config.PendingLink, error) {
	server, err := api.ParseServer(cfg.ServerOrDefault())
	if err != nil {
		return config.PendingLink{}, err
	}
	_, started, err := l.Client.Do(ctx, http.MethodPost, server.String(), "/v1/link/start", map[string]any{}, "")
	if err != nil {
		return config.PendingLink{}, err
	}
	code, _ := started["code"].(string)
	secret, _ := started["claim_secret"].(string)
	verify, _ := started["verify_url"].(string)
	if code == "" || secret == "" || verify == "" {
		return config.PendingLink{}, errors.New("the server's answer to /v1/link/start has no code, claim_secret or verify_url")
	}
	p := config.PendingLink{Code: code, ClaimSecret: secret, Server: server.String()}
	cfg.PendingLink = &p
	RememberSite(cfg, verify)
	if err := config.SavePending(cfg); err != nil {
		return p, err
	}
	logx.Infof("approve this machine in your browser: %s (code %s)", verify, code)
	opened := l.Open(verify)
	if announce || !opened {
		if isTerminal(l.Stderr) {
			fmt.Fprintf(l.Stderr, "\n%s\n", l.heading("Approve this computer"))
			fmt.Fprintf(l.Stderr, "  Open  %s\n  Code  %s\n", verify, code)
			fmt.Fprintln(l.Stderr, "  Sign in to Layerdeck and confirm that the codes match.")
		} else {
			fmt.Fprintf(l.Stderr, "Approve this computer: open %s\n", verify)
			fmt.Fprintf(l.Stderr, "  where you are signed in, and check it shows the code %s\n", code)
		}
	}
	return p, nil
}

// ClaimOnce is one claim. It returns the token once the user approved, ""
// while the link is pending, and an *api.HTTPError (404 or 410) when the
// code expired or was spent. A link started with another server is
// refused before anything is sent: its claim secret is that server's.
func (l *Linker) ClaimOnce(ctx context.Context, cfg *config.Config, p config.PendingLink) (string, error) {
	if p.Server != "" && !api.SameServer(p.Server, cfg.ServerOrDefault()) {
		return "", fmt.Errorf("the pending link %s was started with %s, not %s, so its claim secret is not sent. Start a new link with: %s",
			p.Code, api.Shown(p.Server), api.Shown(cfg.ServerOrDefault()), hint.Command("link"))
	}
	status, body, err := l.Client.Do(ctx, http.MethodPost, cfg.ServerOrDefault(), "/v1/link/claim",
		map[string]any{"code": p.Code, "claim_secret": p.ClaimSecret}, "")
	if err != nil {
		return "", err
	}
	token, _ := body["token"].(string)
	if status != http.StatusOK || token == "" {
		return "", nil // 202: still pending
	}
	// SaveToken drops the pending link too, wherever it was kept.
	if err := config.SaveToken(cfg, token); err != nil {
		return "", err
	}
	where := config.Path()
	if cfg.TokenFile != "" {
		where = cfg.TokenFile
	}
	logx.Infof("linked; token saved to %s", where)
	return token, nil
}

func rateLimited(err error) bool {
	var he *api.HTTPError
	return errors.As(err, &he) && he.Status == http.StatusTooManyRequests
}

func expired(err error) bool {
	var he *api.HTTPError
	return errors.As(err, &he) && (he.Status == http.StatusNotFound || he.Status == http.StatusGone)
}

func (l *Linker) restart(ctx context.Context, cfg *config.Config, p config.PendingLink, announce bool) (config.PendingLink, error) {
	logx.Infof("link code %s expired; starting over", p.Code)
	cfg.PendingLink = nil
	if err := config.SavePending(cfg); err != nil {
		return config.PendingLink{}, err
	}
	return l.Start(ctx, cfg, announce)
}

// pendingFor is the pending link to claim for cfg: complete, and started
// with cfg's server when it says which (Python's imported link does not).
// Any other is set aside, and a new link starts.
func pendingFor(cfg config.Config) *config.PendingLink {
	p := cfg.PendingLink
	if p == nil || p.Code == "" || p.ClaimSecret == "" {
		return nil
	}
	if p.Server != "" && !api.SameServer(p.Server, cfg.ServerOrDefault()) {
		logx.Infof("the pending link %s was started with %s, not %s; starting a new link",
			p.Code, api.Shown(p.Server), api.Shown(cfg.ServerOrDefault()))
		return nil
	}
	return p
}

// canSaveToken says whether a token claimed now could be kept: a
// read-only config without token_file cannot take one (CheckTokenFile
// leaves that case to its callers), and a token_file must take it. Both
// EnsureToken and Interactive call it before any request.
func canSaveToken(cfg config.Config) error {
	if why := config.ReadOnly(); why != "" && cfg.TokenFile == "" {
		return fmt.Errorf("%w. It cannot take a token, so add %s to it naming a file this user can write, then run: %s",
			&config.ReadOnlyError{Path: config.Path(), Reason: why}, config.Line("token_file", "FILE"), hint.Command("link"))
	}
	return config.CheckTokenFile(cfg)
}

// EnsureToken is the slicer hook's step, which never waits: the token if
// linked; else one claim of a pending link; else start a link and return
// "" so that the next slice claims it.
//
// A token that is there is used as it is: a read-only config, or a token
// file managed elsewhere (agenix), only needs to send. Once the token is
// known to be missing (none, or a token file that cannot be read), and
// before any claim or start request, canSaveToken checks that a new one
// could be kept: a token that could not be saved would spend the link and
// leave a live token on the server that nothing holds. Its error, which
// says what to change, comes before the read error.
func (l *Linker) EnsureToken(ctx context.Context, cfg *config.Config) (string, error) {
	token, readErr := cfg.TokenValue()
	if readErr == nil && token != "" {
		return token, nil
	}
	if err := canSaveToken(*cfg); err != nil {
		return "", err
	}
	if readErr != nil {
		return "", readErr
	}
	var err error
	p := config.PendingLink{}
	if pending := pendingFor(*cfg); pending != nil {
		p = *pending
	} else if p, err = l.Start(ctx, cfg, false); err != nil {
		return "", err
	}
	token, err = l.ClaimOnce(ctx, cfg, p)
	if expired(err) {
		_, err = l.restart(ctx, cfg, p, false)
		return "", err
	}
	if err != nil {
		return "", err
	}
	if token == "" {
		logx.Infof("waiting for approval of code %s; will record on the next slice", p.Code)
	}
	return token, nil
}

// Interactive is the link command: start a link if needed and claim every
// PollInterval until the user approves or wait has passed. A 429 means
// wait and try again. It returns "" when the wait ran out.
func (l *Linker) Interactive(ctx context.Context, cfg *config.Config, wait time.Duration) (string, error) {
	// Before the first request: a link that is started, approved and
	// claimed mints a live token, and one that cannot be saved is wasted.
	if err := canSaveToken(*cfg); err != nil {
		return "", err
	}
	var p config.PendingLink
	if pending := pendingFor(*cfg); pending != nil {
		p = *pending
	} else {
		var err error
		if p, err = l.Start(ctx, cfg, true); err != nil {
			return "", err
		}
	}
	deadline := time.Now().Add(wait)
	for {
		token, err := l.ClaimOnce(ctx, cfg, p)
		if expired(err) {
			if p, err = l.restart(ctx, cfg, p, true); err != nil {
				return "", err
			}
			continue
		}
		if err != nil && !rateLimited(err) {
			return "", err
		}
		if token != "" {
			return token, nil
		}
		if !time.Now().Before(deadline) {
			logx.Infof("not approved yet; approve code %s in the browser, then run: %s", p.Code, hint.Command("link"))
			return "", nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(l.PollInterval):
		}
	}
}
