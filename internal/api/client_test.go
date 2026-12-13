package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/netx"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCheckServerAllowsHTTPSAndThisMachineOnly(t *testing.T) {
	ok := []string{"https://api.layerdeck.net", "http://localhost:8080", "http://127.0.0.1:9", "http://[::1]:80", "HTTPS://API.EXAMPLE", "HTTP://LOCALHOST", "http://LocalHost:8080"}
	for _, s := range ok {
		if err := CheckServer(s); err != nil {
			t.Errorf("CheckServer(%q) = %v", s, err)
		}
	}
	for _, s := range []string{"http://layerdeck.example", "ftp://localhost", "localhost:8080", ""} {
		var insecure *InsecureServerError
		if err := CheckServer(s); !errors.As(err, &insecure) {
			t.Errorf("CheckServer(%q) = %v, want InsecureServerError", s, err)
		}
	}
	if got := (&InsecureServerError{Server: "http://x"}).Error(); got != "refusing to send the token to http://x: use https" {
		t.Errorf("message %q", got)
	}
	for _, server := range []string{"http://u:SENTINEL@layerdeck.example/v1", "http://u:SENTINEL@[bad"} {
		if err := CheckServer(server); err == nil || strings.Contains(err.Error(), "SENTINEL") {
			t.Errorf("CheckServer(%q) = %v: the password must not be in the message", server, err)
		}
	}
}

func TestParseServerGivesOneCanonicalForm(t *testing.T) {
	cases := map[string]string{
		"https://api.layerdeck.net":      "https://api.layerdeck.net",
		"HTTPS://API.Example:443/":       "https://api.example",
		"https://api.example:8443/base/": "https://api.example:8443/base",
		"http://LocalHost:80":            "http://localhost",
		"http://127.0.0.1:8080/":         "http://127.0.0.1:8080",
		"http://[::1]:80/":               "http://[::1]",
		"http://[::1]:9":                 "http://[::1]:9",
	}
	for in, want := range cases {
		got, err := ParseServer(in)
		if err != nil || got.String() != want {
			t.Errorf("ParseServer(%q) = %q, %v; want %q", in, got.String(), err, want)
		}
	}
	if !SameServer("https://api.example", "HTTPS://API.EXAMPLE:443/") || SameServer("https://api.example", "https://api.example:8443") {
		t.Error("SameServer does not compare canonical forms")
	}
	if SameServer("https://", "https://") || SameServer("https://u:p@a.example", "https://u:p@a.example") {
		t.Error("an address that does not parse matched itself")
	}
}

// A switch to one of these would drop the credentials and clear the queue
// for a server nothing can reach, or keep a password in the config.
func TestParseServerRefusesAnAddressWithoutAHostOrWithExtras(t *testing.T) {
	for _, s := range []string{"https://", "https:///v1", "https:", "https://u:SENTINEL@api.example", "https://SENTINEL@api.example",
		"https://api.example/?token=SENTINEL", "https://api.example/#SENTINEL", "https://api.example:0", "https://api.example:99999"} {
		var invalid *InvalidServerError
		_, err := ParseServer(s)
		if !errors.As(err, &invalid) {
			t.Errorf("ParseServer(%q) = %v, want an InvalidServerError", s, err)
			continue
		}
		if strings.Contains(err.Error(), "SENTINEL") || !strings.Contains(err.Error(), "https://api.layerdeck.net") {
			t.Errorf("ParseServer(%q): message %q must hide the secret and say what to use", s, err)
		}
	}
	if got := Shown("https://u:SENTINEL@api.example/x?k=SENTINEL#SENTINEL"); strings.Contains(got, "SENTINEL") {
		t.Errorf("Shown = %q", got)
	}
}

// A saved item's path is joined to the server: it must not move the
// request (and the bearer) to another host, whatever it holds.
func TestARequestPathCannotChangeTheDestination(t *testing.T) {
	dials := 0
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials++
		return nil, errors.New("no dial expected")
	}
	c := NewClient("layerdeck/test", dial)
	for _, path := range []string{"@127.0.0.2:9/v1/prints", "//127.0.0.2:9/v1/prints", "http://127.0.0.2:9/x", "v1/prints",
		"/v1/prints?x=1", "/v1/prints#f", "/v1/../admin", "/v1/./prints", `/v1\prints`, "/v1/pr ints", "/v1/@x", "/v1/\x00"} {
		var bad *InvalidPathError
		if _, _, err := c.Do(context.Background(), http.MethodPost, "http://127.0.0.1:8080", path, map[string]any{}, "tok"); !errors.As(err, &bad) {
			t.Errorf("Do(%q) = %v, want an InvalidPathError", path, err)
		}
		if err := CheckPath(path); err == nil {
			t.Errorf("CheckPath(%q) = nil", path)
		}
	}
	for _, path := range []string{"/v1/prints", "/v1/printers/p/jobs/a%2Fb/preview", "/"} {
		if err := CheckPath(path); err != nil {
			t.Errorf("CheckPath(%q) = %v", path, err)
		}
	}
	if dials != 0 {
		t.Errorf("%d dials before the refusal", dials)
	}
}

func TestARequestGoesToTheServersOwnBasePath(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.URL.Path }))
	t.Cleanup(srv.Close)
	if _, _, err := NewClient("t", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL+"/base/", "/v1/prints", map[string]any{}, ""); err != nil {
		t.Fatal(err)
	}
	if got != "/base/v1/prints" {
		t.Errorf("path %q", got)
	}
}

func TestDoSendsCompactJSONWithTheToken(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":"p1"}`)
	}))
	t.Cleanup(srv.Close)
	status, resp, err := NewClient("layerdeck/test", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL+"/", "/v1/prints",
		map[string]any{"b": "<x>", "a": 1}, "mat_abc")
	if err != nil || status != 201 || resp["id"] != "p1" {
		t.Fatalf("Do = %d %v %v", status, resp, err)
	}
	if got.URL.Path != "/v1/prints" || got.Header.Get("Authorization") != "Bearer mat_abc" ||
		got.Header.Get("Content-Type") != "application/json" || got.Header.Get("User-Agent") != "layerdeck/test" {
		t.Errorf("request %s %v", got.URL.Path, got.Header)
	}
	if body != `{"a":1,"b":"<x>"}` {
		t.Errorf("body %q", body)
	}
}

// An outbox item's body is sent as it was saved: Python's NaN, its float
// spelling and its spacing reach the server unchanged.
func TestARawBodyIsSentByteForByte(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.WriteHeader(http.StatusCreated)
	}))
	t.Cleanup(srv.Close)
	const raw = `{"consumptions":[{"slot":0,"estimated_g":NaN}],"big":1e+16,"x":0.0}`
	if _, _, err := NewClient("layerdeck/test", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL, "/v1/prints",
		json.RawMessage(raw), "tok"); err != nil {
		t.Fatal(err)
	}
	if body != raw {
		t.Errorf("sent %q, want %q", body, raw)
	}
}

func TestATokenNeverGoesToARemotePlainHTTPServer(t *testing.T) {
	c := NewClient("layerdeck/test", netx.Dial())
	c.HTTP.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a request left the machine")
		return nil, nil
	})
	_, _, err := c.Do(context.Background(), http.MethodPost, "http://layerdeck.example", "/v1/prints", map[string]any{}, "tok")
	var insecure *InsecureServerError
	if !errors.As(err, &insecure) {
		t.Fatalf("err %v", err)
	}
}

// link sends claim_secret and receives the token without a bearer: that
// too goes only to https or to this machine, and nothing is dialled first.
func TestNoRequestGoesToARemotePlainHTTPServerEvenWithoutAToken(t *testing.T) {
	dials := 0
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials++
		return nil, errors.New("no dial expected")
	}
	c := NewClient("layerdeck/test", dial)
	var insecure *InsecureServerError
	if _, _, err := c.Do(context.Background(), http.MethodPost, "http://layerdeck.example", "/v1/link/claim",
		map[string]any{"code": "ABCD2345", "claim_secret": "s3cret"}, ""); !errors.As(err, &insecure) {
		t.Errorf("Do without a token: %v, want InsecureServerError", err)
	}
	if _, err := c.GetJSON(context.Background(), "http://layerdeck.example/versions.json", "t", 1<<10); !errors.As(err, &insecure) {
		t.Errorf("GetJSON: %v, want InsecureServerError", err)
	}
	resp, err := c.Stream(context.Background(), "http://layerdeck.example", "/v1/bridge/events", "", "t")
	if resp != nil {
		_ = resp.Body.Close()
	}
	if !errors.As(err, &insecure) {
		t.Errorf("Stream: %v, want InsecureServerError", err)
	}
	if dials != 0 {
		t.Errorf("%d dials before the refusal", dials)
	}
}

func TestAnHTTPErrorNeverPrintsTheAnswer(t *testing.T) {
	err := &HTTPError{Status: 400, Body: map[string]any{"error": map[string]any{"message": "SENTINEL"}}}
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Errorf("HTTPError.Error() = %q carries the server's answer", err.Error())
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	followed := false
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/prints", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/elsewhere", func(w http.ResponseWriter, r *http.Request) { followed = true })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	_, _, err := NewClient("t", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL, "/v1/prints", map[string]any{}, "tok")
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusTemporaryRedirect {
		t.Fatalf("err %v", err)
	}
	if followed {
		t.Error("the redirect was followed with the token")
	}
}

func TestAnErrorStatusIsAnHTTPErrorWithItsBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"code":"UNAUTHORIZED"}}`)
	}))
	t.Cleanup(srv.Close)
	_, _, err := NewClient("t", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL, "/v1/prints", map[string]any{}, "tok")
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 401 || he.Error() != "HTTP 401" {
		t.Fatalf("err %v", err)
	}
	if code := he.Body["error"].(map[string]any)["code"]; code != "UNAUTHORIZED" {
		t.Errorf("body %v", he.Body)
	}
}

func TestAPendingAnswerIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{"status":"pending"}`)
	}))
	t.Cleanup(srv.Close)
	status, resp, err := NewClient("t", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL, "/v1/link/claim", map[string]any{}, "")
	if err != nil || status != 202 || resp["status"] != "pending" {
		t.Errorf("Do = %d %v %v", status, resp, err)
	}
}

func TestAnAnswerThatIsNotAJSONObjectIsEmpty(t *testing.T) {
	for _, raw := range []string{"", "<html>", "[1,2]", "null"} {
		if got := JSONOrEmpty([]byte(raw)); got == nil || len(got) != 0 {
			t.Errorf("JSONOrEmpty(%q) = %v", raw, got)
		}
	}
}

func TestEveryConnectionGoesThroughTheGivenDialer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	var dials int
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		dials++
		return netx.Dial()(ctx, network, address)
	}
	if _, _, err := NewClient("t", dial).Do(context.Background(), http.MethodGet, srv.URL, "/", nil, ""); err != nil {
		t.Fatal(err)
	}
	if dials != 1 {
		t.Errorf("%d dials through the given dialer", dials)
	}
}

func TestARetryAfterIsKeptWithTheError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	_, _, err := NewClient("t", netx.Dial()).Do(context.Background(), http.MethodPost, srv.URL, "/v1/prints", map[string]any{}, "tok")
	var he *HTTPError
	if !errors.As(err, &he) || he.Header.Get("Retry-After") != "120" {
		t.Fatalf("err %v", err)
	}
}

func TestADeadlineBoundsTheRequest(t *testing.T) {
	// The handler never reads the body, so the server may not notice the
	// client hang up; release lets it return before srv.Close waits for it.
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) }) // cleanups run last first: before srv.Close
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, _, err := NewClient("t", netx.Dial()).Do(ctx, http.MethodPost, srv.URL, "/v1/prints", map[string]any{}, "tok"); err == nil {
		t.Fatal("no error")
	}
	if time.Since(started) > 2*time.Second {
		t.Error("the deadline was not kept")
	}
}

func TestHostLabelIsShortAndPlain(t *testing.T) {
	cases := map[string]string{
		"bench-pi.local":          "bench-pi",
		"Alice's MacBook Pro.lan": "Alice-s MacBook Pro",
		"":                        "unknown",
		strings.Repeat("a", 100):  strings.Repeat("a", 64),
	}
	for in, want := range cases {
		if got := hostLabelOf(in); got != want {
			t.Errorf("hostLabelOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQuoteSegmentEscapesAllButUnreserved(t *testing.T) {
	cases := map[string]string{"t1": "t1", "a/b c": "a%2Fb%20c", "x:y@z": "x%3Ay%40z", "A-z_0.~": "A-z_0.~"}
	for in, want := range cases {
		if got := QuoteSegment(in); got != want {
			t.Errorf("QuoteSegment(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGetRawReadsTheAnswerAsItIsWithTheToken(t *testing.T) {
	var got *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		_, _ = io.WriteString(w, `[{"id":"p1"}]`)
	}))
	t.Cleanup(srv.Close)
	raw, err := NewClient("layerdeck/test", netx.Dial()).GetRaw(context.Background(), srv.URL, "/v1/bridge/printers", "mat_abc")
	if err != nil || string(raw) != `[{"id":"p1"}]` {
		t.Fatalf("GetRaw = %q, %v", raw, err)
	}
	if got.Method != http.MethodGet || got.URL.Path != "/v1/bridge/printers" ||
		got.Header.Get("Authorization") != "Bearer mat_abc" || got.Header.Get("User-Agent") != "layerdeck/test" {
		t.Errorf("request %s %s %v", got.Method, got.URL.Path, got.Header)
	}
}

func TestGetRawGivesAnErrorStatusAsAnHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"NOT_FOUND"}}`)
	}))
	t.Cleanup(srv.Close)
	raw, err := NewClient("t", netx.Dial()).GetRaw(context.Background(), srv.URL, "/v1/bridge/printers", "tok")
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 404 || raw != nil {
		t.Fatalf("GetRaw = %q, %v", raw, err)
	}
	if code := he.Body["error"].(map[string]any)["code"]; code != "NOT_FOUND" {
		t.Errorf("body %v", he.Body)
	}
}

func TestGetRawRefusesAnAnswerOverOneMiB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(" ", 1<<20+1)))
	}))
	t.Cleanup(srv.Close)
	if raw, err := NewClient("t", netx.Dial()).GetRaw(context.Background(), srv.URL, "/v1/bridge/printers", "tok"); err == nil ||
		!strings.Contains(err.Error(), "1 MiB") {
		t.Errorf("GetRaw = %d bytes, %v", len(raw), err)
	}
}

func TestGetRawNeverSendsTheTokenToARemotePlainHTTPServer(t *testing.T) {
	_, err := NewClient("t", netx.Dial()).GetRaw(context.Background(), "http://layerdeck.example", "/v1/bridge/printers", "tok")
	var insecure *InsecureServerError
	if !errors.As(err, &insecure) {
		t.Errorf("err %v", err)
	}
}
