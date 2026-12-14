// Package update replaces this binary with a newer signed release. The
// website serves one signed manifest per channel (stable, pre-release); the
// manifest names each release file with its SHA-256 and is checked with
// the release key pinned in internal/release. The file itself comes from
// GitHub Releases, over https only, with redirects only to GitHub's
// release hosts, never with an Authorization header, and never larger than
// a cap. A binary a package manager installed is never replaced.
package update

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/layerdeck/cli/internal/api"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/release"
)

const (
	// Stable and PreRelease are the channels.
	Stable     = "stable"
	PreRelease = "pre-release"
	// DefaultSite is the website of the default server.
	DefaultSite = "https://www.layerdeck.net"
	// ReleaseBase is where each release's files are downloaded from:
	// ReleaseBase/v{version}/{name}.
	ReleaseBase = "https://github.com/layerdeck/cli/releases/download"
	// MaxBinary caps a downloaded binary: the largest is about 15 MB.
	MaxBinary = 128 << 20
	// manifestLimit caps a manifest: it is about 2 KB.
	manifestLimit = 256 << 10
	// requestLimit bounds one manifest request; a download has its own.
	requestLimit = 30 * time.Second
	// downloadLimit bounds one binary's download.
	downloadLimit = 10 * time.Minute
)

// GitHubHosts are the hosts a download may be redirected to: GitHub, and
// the hosts it serves release files from.
var GitHubHosts = []string{
	"github.com",
	"objects.githubusercontent.com",
	"release-assets.githubusercontent.com",
	"github-releases.githubusercontent.com",
}

// Channels are the channels a manifest is served for.
var Channels = []string{Stable, PreRelease}

// CheckChannel refuses a channel that is not stable or pre-release.
func CheckChannel(channel string) error {
	if !slices.Contains(Channels, channel) {
		return fmt.Errorf("there is no %q channel. Use stable or pre-release", channel)
	}
	return nil
}

// Source is where releases are described and downloaded.
type Source struct {
	// Site is the website that serves the manifests.
	Site string
	// ReleaseBase is where release files are downloaded from (ReleaseBase
	// in production).
	ReleaseBase string
	// Hosts are the hosts a download may go to, after redirects:
	// GitHubHosts in production. Each is a host, with its port when it
	// has one.
	Hosts []string
	// Key is the pinned release key (release.PublicKey in production).
	Key string
	// MaxSize caps a binary (MaxBinary when 0).
	MaxSize   int64
	UserAgent string

	transport http.RoundTripper
}

// NewSource is the production source for site: it dials through dial and
// trusts the system's roots.
func NewSource(site, userAgent string, dial netx.DialFunc) *Source {
	return &Source{Site: site, ReleaseBase: ReleaseBase, Hosts: GitHubHosts, Key: release.PublicKey,
		UserAgent: userAgent, transport: Transport(dial, nil)}
}

// Transport is the transport a Source uses: through dial, trusting roots
// (the system's when nil).
func Transport(dial netx.DialFunc, roots *x509.CertPool) http.RoundTripper {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dial,
		ForceAttemptHTTP2:     true,
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   api.Timeout,
		ResponseHeaderTimeout: api.Timeout,
		IdleConnTimeout:       90 * time.Second,
	}
}

// WithTransport is s with rt in place of its transport. For tests.
func (s *Source) WithTransport(rt http.RoundTripper) *Source {
	c := *s
	c.transport = rt
	return &c
}

// NoReleaseError: the website serves no manifest for the channel (yet).
type NoReleaseError struct{ Channel, Message string }

func (e *NoReleaseError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("no layerdeck release is published on the %s channel yet", e.Channel)
}

// UnreachableError: the website did not answer, or answered that it
// cannot serve now (a 5xx or 429), as against a manifest it served that
// is refused. Its text is the cause's.
type UnreachableError struct{ Err error }

func (e *UnreachableError) Error() string { return e.Err.Error() }
func (e *UnreachableError) Unwrap() error { return e.Err }

// ManifestURL is the channel's manifest on site.
func ManifestURL(site, channel string) string {
	return strings.TrimRight(site, "/") + "/downloads/layerdeck/" + channel + "/manifest.json"
}

// client is an http.Client that follows at most 5 redirects, each only
// when allowed says the new address may be used.
func (s *Source) client(allowed func(*url.URL) error) *http.Client {
	return &http.Client{
		Transport: s.transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("more than 5 redirects")
			}
			// Nothing here sends a token; make sure no redirect carries one.
			req.Header.Del("Authorization")
			return allowed(req.URL)
		},
	}
}

// httpsOnly allows any https address: what comes back from the website is
// checked against the pinned key, so where it comes from does not count.
func httpsOnly(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("refusing to follow a redirect to %s: not https", u.Redacted())
	}
	return nil
}

// releaseHost allows only https to one of s.Hosts.
func (s *Source) releaseHost(u *url.URL) error {
	if u.Scheme != "https" {
		return fmt.Errorf("refusing to download from %s: not https", u.Redacted())
	}
	if !slices.Contains(s.Hosts, strings.ToLower(u.Host)) {
		return fmt.Errorf("refusing to download from %s: not one of GitHub's release hosts", u.Redacted())
	}
	return nil
}

func (s *Source) get(ctx context.Context, c *http.Client, rawURL string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", s.UserAgent)
	return c.Do(req)
}

// readDoc reads a manifest document of at most manifestLimit bytes.
func readDoc(resp *http.Response, from string) (release.Doc, error) {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, manifestLimit+1))
	if err != nil {
		return release.Doc{}, fmt.Errorf("reading %s: %w", from, err)
	}
	if len(raw) > manifestLimit {
		return release.Doc{}, fmt.Errorf("%s is larger than %d KB, so it is not a manifest", from, manifestLimit>>10)
	}
	var doc release.Doc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return release.Doc{}, fmt.Errorf("%s is not a manifest (%w)", from, err)
	}
	return doc, nil
}

// Manifest is channel's signed manifest from the website, checked with the
// pinned key: the release it names is a layerdeck release on that channel,
// and the document's version is the signed one.
func (s *Source) Manifest(ctx context.Context, channel string) (release.Manifest, error) {
	if err := CheckChannel(channel); err != nil {
		return release.Manifest{}, err
	}
	if err := api.CheckServer(s.Site); err != nil {
		return release.Manifest{}, fmt.Errorf("the website %s cannot be used: %w", api.Shown(s.Site), err)
	}
	from := ManifestURL(s.Site, channel)
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	resp, err := s.get(ctx, s.client(httpsOnly), from)
	if err != nil {
		return release.Manifest{}, &UnreachableError{fmt.Errorf("could not read %s (%w)", from, err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		var answer struct{ Message string }
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = json.Unmarshal(raw, &answer)
		return release.Manifest{}, &NoReleaseError{Channel: channel, Message: oneLine(answer.Message)}
	}
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return release.Manifest{}, &UnreachableError{fmt.Errorf("%s answered HTTP %d", from, resp.StatusCode)}
	}
	if resp.StatusCode != http.StatusOK {
		return release.Manifest{}, fmt.Errorf("%s answered HTTP %d", from, resp.StatusCode)
	}
	doc, err := readDoc(resp, from)
	if err != nil {
		return release.Manifest{}, err
	}
	m, err := release.Verify(doc, s.Key)
	if err != nil {
		return release.Manifest{}, &UntrustedError{fmt.Errorf("the manifest %s is not trusted: %w", from, err)}
	}
	switch {
	case m.Name != "layerdeck":
		return release.Manifest{}, fmt.Errorf("the manifest %s is signed for %q, not layerdeck", from, m.Name)
	case m.Channel != channel:
		return release.Manifest{}, fmt.Errorf("the manifest %s is signed for the %s channel, not %s", from, m.Channel, channel)
	case m.Version != doc.Version:
		return release.Manifest{}, fmt.Errorf("the manifest %s is signed for version %s but says %s", from, m.Version, doc.Version)
	}
	return m, nil
}

// ReleaseManifest is the signed manifest.json of release v{v} on GitHub,
// for --to: any release, not only the one a channel serves now.
func (s *Source) ReleaseManifest(ctx context.Context, v string) (release.Manifest, error) {
	from := strings.TrimRight(s.ReleaseBase, "/") + "/v" + v + "/manifest.json"
	if err := s.firstHop(from); err != nil {
		return release.Manifest{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestLimit)
	defer cancel()
	resp, err := s.get(ctx, s.client(s.releaseHost), from)
	if err != nil {
		return release.Manifest{}, fmt.Errorf("could not read %s (%w)", from, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return release.Manifest{}, fmt.Errorf("there is no layerdeck release %s (%s answered 404)", v, from)
	}
	if resp.StatusCode != http.StatusOK {
		return release.Manifest{}, fmt.Errorf("%s answered HTTP %d", from, resp.StatusCode)
	}
	doc, err := readDoc(resp, from)
	if err != nil {
		return release.Manifest{}, err
	}
	m, err := release.VerifyRelease(doc, s.Key, "v"+v)
	if err != nil {
		return release.Manifest{}, fmt.Errorf("the manifest %s is not trusted: %w", from, err)
	}
	return m, nil
}

// firstHop checks the first address a download goes to, as a redirect is.
func (s *Source) firstHop(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("%q is not an address: %w", rawURL, err)
	}
	return s.releaseHost(u)
}

// DownloadURL is release v's file name.
func (s *Source) DownloadURL(v, name string) string {
	return strings.TrimRight(s.ReleaseBase, "/") + "/v" + v + "/" + name
}

// Download writes release v's file name to w and checks it against want,
// its SHA-256 from a checked manifest. Nothing larger than MaxSize is read.
// On an error, what was written must be thrown away. A w that is an
// Expecter hears the file's size before the first byte.
func (s *Source) Download(ctx context.Context, v, name, want string, w io.Writer) error {
	from := s.DownloadURL(v, name)
	if err := s.firstHop(from); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, downloadLimit)
	defer cancel()
	resp, err := s.get(ctx, s.client(s.releaseHost), from)
	if err != nil {
		return fmt.Errorf("could not download %s (%w)", from, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("could not download %s: HTTP %d", from, resp.StatusCode)
	}
	limit := s.MaxSize
	if limit <= 0 {
		limit = MaxBinary
	}
	if e, ok := w.(Expecter); ok {
		e.Expect(resp.ContentLength)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("could not download %s (%w)", from, err)
	}
	if n > limit {
		return fmt.Errorf("%s is larger than %d MB, so it is not a layerdeck binary", from, limit>>20)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return &ChecksumError{fmt.Errorf("%s does not match the signed manifest: its SHA-256 is %s, the manifest says %s", from, got, want)}
	}
	return nil
}

// UntrustedError is a channel manifest whose signature does not check
// out with the pinned key.
type UntrustedError struct{ Err error }

func (e *UntrustedError) Error() string { return e.Err.Error() }
func (e *UntrustedError) Unwrap() error { return e.Err }

// ChecksumError is a downloaded file whose SHA-256 is not the signed
// manifest's.
type ChecksumError struct{ Err error }

func (e *ChecksumError) Error() string { return e.Err.Error() }
func (e *ChecksumError) Unwrap() error { return e.Err }

// Expecter is a download's writer that is told the file's size first:
// bytes, -1 when the host does not say.
type Expecter interface{ Expect(total int64) }

// oneLine is s on one line, at most 300 characters: a server's message.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}
