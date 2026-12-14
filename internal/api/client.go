// Package api is the HTTP side of the client: the requests the Python
// scripts make, with the same rules. A token goes only to https, or to
// plain http on this machine; a redirect is never followed, because it
// would replay the token to wherever it points.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/netx"

	// CA roots for a system that has none (a minimal container). Used only
	// when the platform has no roots of its own.
	_ "golang.org/x/crypto/x509roots/fallback"
)

// Timeout bounds the connect, the TLS handshake and the wait for an answer:
// a slice must not hang on a dead server.
const Timeout = 15 * time.Second

// requestLimit bounds a whole request and its answer.
const requestLimit = 2 * time.Minute

// HTTPError is an answer outside 2xx, redirects included. Header carries
// Retry-After for a 429. Error() is only the status: the answer may carry
// anything, so a caller that shows or stores Body bounds it itself.
type HTTPError struct {
	Status int
	Body   map[string]any
	Header http.Header
}

func (e *HTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.Status) }

// InsecureServerError: the token would travel in clear text to another
// machine.
type InsecureServerError struct{ Server string }

func (e *InsecureServerError) Error() string {
	return fmt.Sprintf("refusing to send the token to %s: use https", withoutUser(e.Server))
}

// InvalidServerError: the server address cannot be used: no host, a user
// name or password, a query or a fragment, a bad port, or not an address.
type InvalidServerError struct{ Server, Reason string }

func (e *InvalidServerError) Error() string {
	return fmt.Sprintf("the server address %s %s. Use an address like https://api.layerdeck.net, with no user name, password, query or fragment",
		withoutUser(e.Server), e.Reason)
}

// InvalidPathError: a request path that could take the request somewhere
// else than the server. Nothing was sent.
type InvalidPathError struct{ Path, Reason string }

func (e *InvalidPathError) Error() string {
	return fmt.Sprintf("refusing the request path %q: it %s, so the request could go to another address. Nothing was sent", e.Path, e.Reason)
}

// withoutUser is the address without a user name, password, query or
// fragment, for messages.
func withoutUser(server string) string {
	if !strings.ContainsAny(server, "@?#") {
		return server
	}
	u, err := url.Parse(server)
	if err != nil {
		return "the configured server (not a valid URL)"
	}
	u.User, u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = nil, "", false, "", ""
	return u.String()
}

var localHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// Server is a checked server address in its one canonical form: scheme and
// host in lower case, no default port, the path without a trailing slash,
// and no user name, password, query or fragment.
type Server struct{ Scheme, Host, Path string }

func (s Server) String() string { return s.Scheme + "://" + s.Host + s.Path }

// ParseServer is the one parse of a server address. It refuses any
// address but https, or plain http on this machine (local development),
// with an *InsecureServerError, and one without a host, with a user name
// or password, a query, a fragment or a bad port with an
// *InvalidServerError. url.Parse lowercases the scheme; the host is
// lowercased here, so HTTP://LOCALHOST is this machine too.
func ParseServer(raw string) (Server, error) {
	invalid := func(why string) (Server, error) { return Server{}, &InvalidServerError{Server: raw, Reason: why} }
	u, err := url.Parse(raw)
	if err != nil {
		return invalid("is not a valid address")
	}
	if u.User != nil {
		return invalid("holds a user name or password")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return Server{}, &InsecureServerError{Server: raw}
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case u.Opaque != "" || host == "":
		return invalid("has no host")
	case u.RawQuery != "" || u.ForceQuery:
		return invalid("has a query (?...)")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return invalid("has a fragment (#...)")
	}
	if u.Scheme == "http" && !localHosts[host] {
		return Server{}, &InsecureServerError{Server: raw}
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return invalid("has a port that is not a number from 1 to 65535")
		}
		defaultPort := (u.Scheme == "https" && n == 443) || (u.Scheme == "http" && n == 80)
		if !defaultPort {
			host += ":" + strconv.Itoa(n)
		}
	}
	return Server{Scheme: u.Scheme, Host: host, Path: strings.TrimRight(u.EscapedPath(), "/")}, nil
}

// CheckServer is ParseServer's verdict alone.
func CheckServer(server string) error {
	_, err := ParseServer(server)
	return err
}

// SameServer reports whether a and b are one server: both parse and have
// one canonical form. An address that does not parse matches nothing.
func SameServer(a, b string) bool {
	sa, err := ParseServer(a)
	if err != nil {
		return false
	}
	sb, err := ParseServer(b)
	return err == nil && sa == sb
}

// Shown is an address for a message or a listing: its canonical form when
// it parses, else the address without a user name, password, query or
// fragment.
func Shown(server string) string {
	if s, err := ParseServer(server); err == nil {
		return s.String()
	}
	return withoutUser(server)
}

// CheckPath accepts a request path that can only extend the server's own
// address: one leading "/", and no "?", "#", backslash, "@", space,
// control character or "." or ".." segment.
func CheckPath(path string) error {
	bad := func(why string) error { return &InvalidPathError{Path: path, Reason: why} }
	switch {
	case !strings.HasPrefix(path, "/"):
		return bad("does not start with /")
	case strings.HasPrefix(path, "//"):
		return bad("starts with //, which names another host")
	case strings.ContainsAny(path, "?#\\@"):
		return bad("holds ?, #, \\ or @")
	}
	for _, r := range path {
		if r <= ' ' || r == 0x7f {
			return bad("holds a space or a control character")
		}
	}
	for _, seg := range strings.Split(path[1:], "/") {
		if seg == "." || seg == ".." {
			return bad("holds a . or .. segment")
		}
	}
	return nil
}

// target is the URL of path on server, built from the parsed server and a
// checked path, and checked again to keep the server's scheme and host.
func target(server, path, query string) (string, error) {
	base, err := ParseServer(server)
	if err != nil {
		return "", err
	}
	if err := CheckPath(path); err != nil {
		return "", err
	}
	u, err := url.Parse(base.String() + path)
	if err != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.User != nil {
		return "", &InvalidPathError{Path: path, Reason: "does not stay on the server"}
	}
	if strings.Contains(query, "#") {
		return "", &InvalidPathError{Path: path + "?" + query, Reason: "holds a fragment"}
	}
	u.RawQuery = query
	return u.String(), nil
}

// Client sends the client's requests.
type Client struct {
	HTTP      *http.Client
	UserAgent string
}

// NewClient is a client that dials through dial (netx.Dial() in
// production, the loopback-only dialer in tests) and never follows a
// redirect.
func NewClient(userAgent string, dial netx.DialFunc) *Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dial,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   Timeout,
		ResponseHeaderTimeout: Timeout,
		ExpectContinueTimeout: time.Second,
	}
	return &Client{
		HTTP: &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		UserAgent: userAgent,
	}
}

func encode(body any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(body); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// JSONOrEmpty is the answer as a JSON object, or an empty one.
func JSONOrEmpty(raw []byte) map[string]any {
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// answerLimit bounds an answer the client reads.
const answerLimit = 1 << 20

// Do sends one request with a compact JSON body (when body is not nil) and
// the token (when it is not ""). A json.RawMessage body is sent byte for
// byte, never re-encoded: an outbox item's body is printhook.Encode's
// bytes, or Python's, and may hold NaN, which encoding/json refuses. It
// returns the status and the answer as a JSON object; a status outside 2xx
// is also an *HTTPError. A deadline on ctx bounds it (the outbox's flush
// budget); requestLimit always does. The address is checked first, token
// or not: a link's claim_secret and the token that comes back are as
// secret as a bearer.
func (c *Client) Do(ctx context.Context, method, server, path string, body any, token string) (int, map[string]any, error) {
	var data []byte
	if raw, ok := body.(json.RawMessage); ok {
		data = raw
	} else if body != nil {
		var err error
		if data, err = encode(body); err != nil {
			return 0, nil, err
		}
	}
	status, header, raw, err := c.send(ctx, method, server, path, body != nil, data, token, answerLimit)
	if err != nil {
		return 0, nil, err
	}
	answer := JSONOrEmpty(raw)
	if status < 200 || status > 299 {
		return status, answer, &HTTPError{Status: status, Body: answer, Header: header}
	}
	return status, answer, nil
}

// GetRaw is a GET with the token (when it is not "") that returns the
// answer as it is, for an answer that is not a JSON object (a list). An
// answer over 1 MiB is an error; a status outside 2xx is an *HTTPError.
// The address is checked first, as in Do.
func (c *Client) GetRaw(ctx context.Context, server, path, token string) ([]byte, error) {
	status, header, raw, err := c.send(ctx, http.MethodGet, server, path, false, nil, token, answerLimit+1)
	if err != nil {
		return nil, err
	}
	if status < 200 || status > 299 {
		return nil, &HTTPError{Status: status, Body: JSONOrEmpty(raw), Header: header}
	}
	if len(raw) > answerLimit {
		return nil, fmt.Errorf("the answer of %s%s is larger than 1 MiB", Shown(server), path)
	}
	return raw, nil
}

// send is one request to path on server, with body as JSON when hasBody,
// and the token when it is not "". It returns the status, the headers and
// at most limit bytes of the answer.
func (c *Client) send(ctx context.Context, method, server, path string, hasBody bool, body []byte, token string, limit int64) (int, http.Header, []byte, error) {
	to, err := target(server, path, "")
	if err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if hasBody {
		reader = bytes.NewReader(body)
	}
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, to, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("User-Agent", c.UserAgent)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if cerr := resp.Body.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return 0, nil, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

// GetJSON fetches a public JSON document (versions.json), over https or
// http to this machine, without a token, reading at most limit bytes.
func (c *Client) GetJSON(ctx context.Context, rawURL, userAgent string, limit int64) (map[string]any, error) {
	doc, err := ParseServer(rawURL)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, doc.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if cerr := resp.Body.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &HTTPError{Status: resp.StatusCode, Body: JSONOrEmpty(raw), Header: resp.Header}
	}
	return JSONOrEmpty(raw), nil
}

// Stream opens a text/event-stream with the token. The caller closes the
// body and bounds silence itself; ctx ends the stream.
func (c *Client) Stream(ctx context.Context, server, pathAndQuery, token, userAgent string) (*http.Response, error) {
	path, query, _ := strings.Cut(pathAndQuery, "?")
	to, err := target(server, path, query)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, to, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close() // the answer is read; a close error changes nothing
		return nil, &HTTPError{Status: resp.StatusCode, Body: JSONOrEmpty(raw), Header: resp.Header}
	}
	return resp, nil
}

var labelRE = regexp.MustCompile(`[^A-Za-z0-9._ -]`)

func hostLabelOf(name string) string {
	short, _, _ := strings.Cut(name, ".")
	label := labelRE.ReplaceAllString(short, "-")
	if len(label) > 64 {
		label = label[:64]
	}
	if label == "" {
		return "unknown"
	}
	return label
}

// HostLabel is the short host name as the website shows it: at most 64
// letters, digits, dots, dashes, underscores and spaces.
func HostLabel() string {
	name, _ := os.Hostname()
	return hostLabelOf(name)
}

// QuoteSegment is Python's urllib.parse.quote(s, safe=""): everything but
// letters, digits and _.-~ is percent-encoded.
func QuoteSegment(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '_' || c == '.' || c == '-' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
