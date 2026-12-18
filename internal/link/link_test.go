package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/logx"
	"github.com/layerdeck/cli/internal/netx"
)

type reply struct {
	status int
	body   string
}

type recorded struct {
	path, auth string
	body       map[string]any
}

// fakeServer answers POSTs in order and records them (FakeServer in
// test_layerdeck_print.py). It answers 500 once the script runs out.
type fakeServer struct {
	mu       sync.Mutex
	replies  []reply
	requests []recorded
	url      string
}

func newFakeServer(t *testing.T, replies ...reply) *fakeServer {
	t.Helper()
	f := &fakeServer{replies: replies}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		f.mu.Lock()
		f.requests = append(f.requests, recorded{r.URL.Path, r.Header.Get("Authorization"), body})
		next := reply{500, "{}"}
		if len(f.replies) > 0 {
			next, f.replies = f.replies[0], f.replies[1:]
		}
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		_, _ = io.WriteString(w, next.body)
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

func (f *fakeServer) paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.requests {
		out = append(out, r.path)
	}
	return out
}

func setup(t *testing.T, cfg config.Config) (*Linker, *[]string, *bytes.Buffer) {
	t.Helper()
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	t.Cleanup(logx.SetOutput(&logs))
	var opened []string
	l := New(api.NewClient("layerdeck/test", netx.Dial()), io.Discard)
	l.Open = func(u string) bool { opened = append(opened, u); return true }
	l.PollInterval = time.Millisecond
	return l, &opened, &logs
}

func load(t *testing.T) config.Config {
	t.Helper()
	c, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const started = `{"code":"ABCD2345","claim_secret":"s3cret","verify_url":"http://web/link?code=ABCD2345","expires_at":"2026-08-29T12:00:00Z"}`

func TestTheFirstRunStartsALinkAndOpensTheBrowser(t *testing.T) {
	srv := newFakeServer(t, reply{201, started}, reply{202, `{"status":"pending"}`})
	l, opened, logs := setup(t, config.Config{Server: srv.url})
	cfg := load(t)
	token, err := l.EnsureToken(context.Background(), &cfg)
	if err != nil || token != "" {
		t.Fatalf("EnsureToken = %q, %v", token, err)
	}
	if !reflect.DeepEqual(*opened, []string{"http://web/link?code=ABCD2345"}) {
		t.Errorf("opened %v", *opened)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/start", "/v1/link/claim"}) {
		t.Errorf("requests %v", srv.paths())
	}
	saved := load(t)
	if saved.PendingLink == nil || saved.PendingLink.Code != "ABCD2345" || saved.Token != "" || saved.Site != "http://web" {
		t.Errorf("saved %+v", saved)
	}
	if !strings.Contains(strings.ToLower(logs.String()), "approve") {
		t.Errorf("log %q", logs.String())
	}
}

func TestTheNextRunClaimsThePendingLink(t *testing.T) {
	srv := newFakeServer(t, reply{200, `{"token":"mat_new"}`})
	l, opened, _ := setup(t, config.Config{Server: srv.url, PendingLink: &config.PendingLink{Code: "ABCD2345", ClaimSecret: "s3cret"}})
	cfg := load(t)
	token, err := l.EnsureToken(context.Background(), &cfg)
	if err != nil || token != "mat_new" {
		t.Fatalf("EnsureToken = %q, %v", token, err)
	}
	if len(*opened) != 0 {
		t.Error("the browser was opened again")
	}
	if want := map[string]any{"code": "ABCD2345", "claim_secret": "s3cret"}; !reflect.DeepEqual(srv.requests[0].body, want) {
		t.Errorf("claim body %v", srv.requests[0].body)
	}
	if saved := load(t); saved.Token != "mat_new" || saved.PendingLink != nil {
		t.Errorf("saved %+v", saved)
	}
}

func TestATokenFileTakesTheNewToken(t *testing.T) {
	srv := newFakeServer(t, reply{200, `{"token":"mat_new"}`})
	tokenFile := filepath.Join(t.TempDir(), "token")
	l, _, _ := setup(t, config.Config{Server: srv.url, TokenFile: tokenFile, PendingLink: &config.PendingLink{Code: "A", ClaimSecret: "s"}})
	cfg := load(t)
	if token, err := l.EnsureToken(context.Background(), &cfg); err != nil || token != "mat_new" {
		t.Fatalf("EnsureToken = %q, %v", token, err)
	}
	if raw, _ := os.ReadFile(tokenFile); string(raw) != "mat_new\n" {
		t.Errorf("token file %q", raw)
	}
	if saved := load(t); saved.Token != "" || saved.PendingLink != nil {
		t.Errorf("saved %+v", saved)
	}
}

func TestAnExpiredLinkIsDroppedAndStartedAgain(t *testing.T) {
	srv := newFakeServer(t,
		reply{410, `{"error":{"code":"NOT_FOUND"}}`},
		reply{201, `{"code":"NEW12345","claim_secret":"s2","verify_url":"http://web/link?code=NEW12345"}`},
	)
	l, _, _ := setup(t, config.Config{Server: srv.url, PendingLink: &config.PendingLink{Code: "OLD00000", ClaimSecret: "s1"}})
	cfg := load(t)
	if token, err := l.EnsureToken(context.Background(), &cfg); err != nil || token != "" {
		t.Fatalf("EnsureToken = %q, %v", token, err)
	}
	if code := load(t).PendingLink.Code; code != "NEW12345" {
		t.Errorf("pending code %v", code)
	}
}

func TestAnAlreadyLinkedComputerSendsNothing(t *testing.T) {
	srv := newFakeServer(t)
	l, _, _ := setup(t, config.Config{Server: srv.url, Token: "mat_abc"})
	cfg := load(t)
	if token, _ := l.EnsureToken(context.Background(), &cfg); token != "mat_abc" || len(srv.paths()) != 0 {
		t.Errorf("token %q, requests %v", token, srv.paths())
	}
}

func TestInteractiveWaitsThroughPendingAndRateLimits(t *testing.T) {
	srv := newFakeServer(t,
		reply{201, started},
		reply{202, `{"status":"pending"}`},
		reply{429, `{"error":{"code":"RATE_LIMITED"}}`},
		reply{200, `{"token":"mat_new"}`},
	)
	l, _, _ := setup(t, config.Config{Server: srv.url})
	cfg := load(t)
	if token, err := l.Interactive(context.Background(), &cfg, time.Minute); err != nil || token != "mat_new" {
		t.Fatalf("Interactive = %q, %v", token, err)
	}
}

func TestInteractiveGivesUpWhenTheWaitRunsOutAndSaysWhatToRun(t *testing.T) {
	defer hint.SetProgram("/home/me/layerdeck/layerdeck")()
	srv := newFakeServer(t, reply{201, started}, reply{202, `{"status":"pending"}`})
	l, _, logs := setup(t, config.Config{Server: srv.url})
	cfg := load(t)
	if token, err := l.Interactive(context.Background(), &cfg, 0); err != nil || token != "" {
		t.Fatalf("Interactive = %q, %v", token, err)
	}
	if !strings.Contains(logs.String(), "then run: /home/me/layerdeck/layerdeck link") {
		t.Errorf("log %q", logs.String())
	}
}

// readOnly makes the config read-only on every OS: on Windows os.Chmod
// without the owner write bit sets the read-only attribute.
func readOnly(t *testing.T) {
	t.Helper()
	if err := os.Chmod(config.Path(), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(config.Path(), 0o600) })
}

func TestAReadOnlyConfigWithoutATokenFileCannotLink(t *testing.T) {
	pending := &config.PendingLink{Code: "A", ClaimSecret: "s"}
	for _, where := range []string{"no pending link", "a pending link in the config", "a pending link in the state folder"} {
		t.Run(where, func(t *testing.T) {
			// Any request at all is a failure: a claim would mint a token
			// nothing can keep, and a start is wasted on every slice.
			srv := newFakeServer(t, reply{201, started}, reply{200, `{"token":"mat_new"}`})
			cfg := config.Config{Server: srv.url}
			if where == "a pending link in the config" {
				cfg.PendingLink = pending
			}
			l, _, _ := setup(t, cfg)
			if where == "a pending link in the state folder" {
				// As config.SavePending writes it: this config's own file,
				// with its path and server.
				abs, err := filepath.Abs(config.Path())
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(map[string]string{"config": abs, "server": srv.url,
					"code": pending.Code, "claim_secret": pending.ClaimSecret})
				if err := os.MkdirAll(filepath.Dir(config.PendingPath()), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(config.PendingPath(), raw, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Remove(config.PendingPath()) })
			}
			readOnly(t)
			cfg = load(t)
			if (where == "no pending link") != (cfg.PendingLink == nil) {
				t.Fatalf("loaded pending link %+v", cfg.PendingLink)
			}
			var ro *config.ReadOnlyError
			_, err := l.Interactive(context.Background(), &cfg, 0)
			if !errors.As(err, &ro) || !strings.Contains(err.Error(), `"token_file"`) || len(srv.paths()) != 0 {
				t.Errorf("link: err %v, requests %v", err, srv.paths())
			}
			cfg = load(t)
			_, err = l.EnsureToken(context.Background(), &cfg)
			if !errors.As(err, &ro) || !strings.Contains(err.Error(), `"token_file"`) || len(srv.paths()) != 0 {
				t.Errorf("hook: err %v, requests %v", err, srv.paths())
			}
		})
	}
}

// Runs on Windows CI too: the read-only attribute makes the config
// read-only there, and the first claim writes the token file.
func TestAFirstLinkWithAReadOnlyConfigKeepsThePendingLinkInTheStateFolder(t *testing.T) {
	srv := newFakeServer(t,
		reply{201, started}, reply{202, `{"status":"pending"}`}, // first slice
		reply{200, `{"token":"mat_new"}`}, // second slice
	)
	tokenFile := filepath.Join(t.TempDir(), "token") // does not exist yet
	l, _, _ := setup(t, config.Config{Server: srv.url, TokenFile: tokenFile})
	readOnly(t)
	before, err := os.ReadFile(config.Path())
	if err != nil {
		t.Fatal(err)
	}
	cfg := load(t)
	if token, err := l.EnsureToken(context.Background(), &cfg); err != nil || token != "" {
		t.Fatalf("first slice: EnsureToken = %q, %v", token, err)
	}
	if _, err := os.Stat(config.PendingPath()); err != nil {
		t.Fatalf("the pending link was not kept: %v", err)
	}
	cfg = load(t)
	if cfg.PendingLink == nil || cfg.PendingLink.Code != "ABCD2345" {
		t.Fatalf("the next run does not see the pending link: %+v", cfg.PendingLink)
	}
	if token, err := l.EnsureToken(context.Background(), &cfg); err != nil || token != "mat_new" {
		t.Fatalf("second slice: EnsureToken = %q, %v", token, err)
	}
	if raw, _ := os.ReadFile(tokenFile); string(raw) != "mat_new\n" {
		t.Errorf("token file %q", raw)
	}
	if _, err := os.Stat(config.PendingPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the pending link stayed after the claim: %v", err)
	}
	if after, _ := os.ReadFile(config.Path()); !bytes.Equal(before, after) {
		t.Error("the read-only config was written")
	}
}

// A token file that SaveToken would refuse fails at once: no link is
// started, approved and claimed for a token that cannot be kept.
func TestATokenFileThatCannotTakeTheTokenFailsBeforeAnyRequest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file modes and symlinks")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "agenix-token")
	if err := os.WriteFile(target, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinked := filepath.Join(dir, "linked-token")
	if err := os.Symlink(target, symlinked); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "ro-token")
	if err := os.WriteFile(readOnly, []byte("\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	notAFolder := filepath.Join(dir, "not-a-folder")
	if err := os.WriteFile(notAFolder, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"a symlink":                     symlinked,
		"a 0400 file":                   readOnly,
		"a folder that is a file":       filepath.Join(notAFolder, "token"),
		"a file above a missing folder": filepath.Join(notAFolder, "secrets", "token"),
	}
	if os.Geteuid() != 0 { // root creates into a 0500 folder
		locked := filepath.Join(dir, "locked")
		if err := os.Mkdir(locked, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
		cases["a missing folder under a 0500 folder"] = filepath.Join(locked, "secrets", "token")
	}
	for name, tokenFile := range cases {
		for _, pending := range []*config.PendingLink{nil, {Code: "A", ClaimSecret: "s"}} {
			srv := newFakeServer(t, reply{201, started}, reply{200, `{"token":"mat_new"}`})
			l, _, _ := setup(t, config.Config{Server: srv.url, TokenFile: tokenFile, PendingLink: pending})
			cfg := load(t)
			_, err := l.Interactive(context.Background(), &cfg, time.Minute)
			var tf *config.TokenFileError
			if !errors.As(err, &tf) || len(srv.paths()) != 0 {
				t.Errorf("%s, pending %v: link err %v, requests %v", name, pending != nil, err, srv.paths())
			}
			cfg = load(t)
			if _, err := l.EnsureToken(context.Background(), &cfg); !errors.As(err, &tf) || len(srv.paths()) != 0 {
				t.Errorf("%s, pending %v: hook err %v, requests %v", name, pending != nil, err, srv.paths())
			}
		}
	}
}

// A token that is there is used, whatever could be written: a read-only
// config with a token, or one whose token_file is a symlink managed
// elsewhere, only needs to send, and no request is made.
func TestALinkedReadOnlySetupSendsWithItsToken(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "agenix-token")
	if err := os.WriteFile(target, []byte("mat_file\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	tokenFile := target
	if runtime.GOOS != "windows" {
		tokenFile = filepath.Join(dir, "linked-token")
		if err := os.Symlink(target, tokenFile); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		cfg  config.Config
		want string
	}{
		{config.Config{Token: "mat_config"}, "mat_config"},
		{config.Config{TokenFile: tokenFile}, "mat_file"},
	} {
		srv := newFakeServer(t)
		c.cfg.Server = srv.url
		l, _, _ := setup(t, c.cfg)
		readOnly(t)
		cfg := load(t)
		if token, err := l.EnsureToken(context.Background(), &cfg); token != c.want || err != nil || len(srv.paths()) != 0 {
			t.Errorf("EnsureToken = %q, %v, requests %v; want %q", token, err, srv.paths(), c.want)
		}
	}
}

// A pending link started with another server (a server change, a hand
// edit) is never claimed here: its claim secret is that server's.
func TestAPendingLinkFromAnotherServerIsNeverClaimed(t *testing.T) {
	srv := newFakeServer(t, reply{201, started}, reply{202, `{"status":"pending"}`})
	foreign := config.PendingLink{Code: "OLD00000", ClaimSecret: "old-secret", Server: "https://old.example"}
	l, _, _ := setup(t, config.Config{Server: srv.url, PendingLink: &foreign})
	cfg := load(t)
	if _, err := l.ClaimOnce(context.Background(), &cfg, foreign); err == nil || len(srv.paths()) != 0 {
		t.Fatalf("ClaimOnce = %v, requests %v; want a refusal before any request", err, srv.paths())
	}
	if token, err := l.EnsureToken(context.Background(), &cfg); err != nil || token != "" {
		t.Fatalf("EnsureToken = %q, %v", token, err)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/start", "/v1/link/claim"}) {
		t.Errorf("requests %v", srv.paths())
	}
	for _, r := range srv.requests {
		if r.body["claim_secret"] == "old-secret" {
			t.Errorf("the old server's claim secret was sent to %s", r.path)
		}
	}
	if saved := load(t); saved.PendingLink == nil || saved.PendingLink.Code != "ABCD2345" || !api.SameServer(saved.PendingLink.Server, srv.url) {
		t.Errorf("saved %+v", saved.PendingLink)
	}
}

// Two --config files share one state folder. The first, read-only with a
// token_file, keeps its pending link there; the second, for another
// server, never claims it and starts its own link.
func TestTwoConfigsSharingAStateFolderNeverShareAClaim(t *testing.T) {
	first := newFakeServer(t, reply{201, started}, reply{202, `{"status":"pending"}`})
	second := newFakeServer(t, reply{201, `{"code":"SECOND23","claim_secret":"s2","verify_url":"http://web/link?code=SECOND23"}`},
		reply{202, `{"status":"pending"}`})
	l, _, _ := setup(t, config.Config{Server: first.url, TokenFile: filepath.Join(t.TempDir(), "token")})
	readOnly(t)
	cfg := load(t)
	if _, err := l.EnsureToken(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(config.Config{Server: second.url}); err != nil {
		t.Fatal(err)
	}
	other := load(t)
	if other.PendingLink != nil {
		t.Fatalf("the second config read the first one's claim: %+v", other.PendingLink)
	}
	if _, err := l.EnsureToken(context.Background(), &other); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(second.paths(), []string{"/v1/link/start", "/v1/link/claim"}) || len(first.paths()) != 2 {
		t.Errorf("first %v, second %v", first.paths(), second.paths())
	}
	for _, r := range second.requests {
		if r.body["claim_secret"] == "s3cret" {
			t.Error("the first config's claim secret went to the second server")
		}
	}
}

func TestLinkingRefusesAPlainHTTPServerBeforeSendingTheClaimSecret(t *testing.T) {
	for _, cfg := range []config.Config{
		{Server: "http://layerdeck.example"},
		{Server: "http://layerdeck.example", PendingLink: &config.PendingLink{Code: "A", ClaimSecret: "s3cret"}},
	} {
		l, _, _ := setup(t, cfg)
		loaded := load(t)
		_, err := l.EnsureToken(context.Background(), &loaded)
		var insecure *api.InsecureServerError
		if !errors.As(err, &insecure) {
			t.Errorf("pending %v: err %v, want an InsecureServerError", cfg.PendingLink != nil, err)
		}
	}
}

func TestOnlyWebAddressesAreOpenedAndNeverOverSSH(t *testing.T) {
	for _, u := range []string{"file:///etc/passwd", "javascript:alert(1)", ""} {
		if OpenBrowser(u) {
			t.Errorf("OpenBrowser(%q) opened something", u)
		}
	}
	t.Setenv("SSH_CONNECTION", "10.0.0.2 50000 10.0.0.1 22")
	t.Setenv("DISPLAY", ":0")
	if OpenBrowser("https://www.layerdeck.net/link") {
		t.Error("a browser was opened over SSH")
	}
}

// A crash between the token write and the removal of the pending link's
// file can leave both (config.Load returns them together). The token wins:
// the hook sends with it and claims nothing.
func TestAPresentTokenWinsOverAPendingLinkLeftBehindByACrash(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte("mat_file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending := &config.PendingLink{Code: "A", ClaimSecret: "s"}
	for _, c := range []struct {
		cfg  config.Config
		want string
	}{
		{config.Config{Token: "mat_config", PendingLink: pending}, "mat_config"},
		{config.Config{TokenFile: tokenFile, PendingLink: pending}, "mat_file"},
	} {
		srv := newFakeServer(t, reply{200, `{"token":"mat_other"}`})
		c.cfg.Server = srv.url
		l, _, _ := setup(t, c.cfg)
		cfg := load(t)
		if cfg.PendingLink == nil {
			t.Fatal("the pending link did not load next to the token")
		}
		if token, err := l.EnsureToken(context.Background(), &cfg); token != c.want || err != nil || len(srv.paths()) != 0 {
			t.Errorf("EnsureToken = %q, %v, requests %v; want %q and no request", token, err, srv.paths(), c.want)
		}
	}
}

// link relinks a computer that has a token (a revoked one: hint.RejectedToken
// says to run it). A pending link beside the token is the user's own
// unfinished relink or a spent one; the server tells which, and a spent one
// starts a new link. Nothing sends the token: no request carries a bearer.
func TestInteractiveRelinksAndNeverSendsAnAuthorization(t *testing.T) {
	srv := newFakeServer(t,
		reply{410, `{"error":{"code":"NOT_FOUND"}}`},
		reply{201, started},
		reply{200, `{"token":"mat_new"}`},
	)
	l, _, _ := setup(t, config.Config{Server: srv.url, Token: "mat_old", PendingLink: &config.PendingLink{Code: "SPENT000", ClaimSecret: "s1"}})
	cfg := load(t)
	if token, err := l.Interactive(context.Background(), &cfg, time.Minute); err != nil || token != "mat_new" {
		t.Fatalf("Interactive = %q, %v", token, err)
	}
	if !reflect.DeepEqual(srv.paths(), []string{"/v1/link/claim", "/v1/link/start", "/v1/link/claim"}) {
		t.Errorf("requests %v", srv.paths())
	}
	for _, r := range srv.requests {
		if r.auth != "" {
			t.Errorf("%s carried an Authorization header", r.path)
		}
	}
	if saved := load(t); saved.Token != "mat_new" || saved.PendingLink != nil {
		t.Errorf("saved %+v", saved)
	}
}

func TestParseLinkToken(t *testing.T) {
	goodSecret := strings.Repeat("a1", 32)
	code, secret, ok := ParseLinkToken(" abcd2345." + strings.ToUpper(goodSecret) + " \n")
	if !ok || code != "ABCD2345" || secret != goodSecret {
		t.Fatalf("ParseLinkToken valid = (%q, %q, %v)", code, secret, ok)
	}
	for _, bad := range []string{
		"",
		"ABCD2345",
		"ABCD234." + goodSecret,
		"ABCD2345." + goodSecret[:63],
		"ABCD2345." + strings.Repeat("zz", 32),
		"ABCD-345." + goodSecret,
		"ABCD2345." + goodSecret + ".extra",
	} {
		if _, _, ok := ParseLinkToken(bad); ok {
			t.Errorf("ParseLinkToken(%q) = ok, want false", bad)
		}
	}
}
