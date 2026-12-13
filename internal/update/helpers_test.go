package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"

	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/release"
)

// fixture is a website and a release host, both TLS on this machine, and
// a release key of the test's own.
type fixture struct {
	t       *testing.T
	key     ed25519.PrivateKey
	pinned  string
	site    *httptest.Server
	host    *httptest.Server
	mu      sync.Mutex
	docs    map[string][]byte // path on the site -> body
	files   map[string][]byte // path on the release host -> body
	headers []http.Header     // every request's headers, both servers
	roots   *x509.CertPool
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, key: key, pinned: base64.StdEncoding.EncodeToString(pub),
		docs: map[string][]byte{}, files: map[string][]byte{}}
	serve := func(table map[string][]byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.headers = append(f.headers, r.Header.Clone())
			body, ok := table[r.URL.Path]
			f.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"no_release","message":"No layerdeck release is published on the pre-release channel yet."}`))
				return
			}
			_, _ = w.Write(body)
		}
	}
	f.site = httptest.NewTLSServer(serve(f.docs))
	t.Cleanup(f.site.Close)
	f.host = httptest.NewTLSServer(serve(f.files))
	t.Cleanup(f.host.Close)
	f.roots = x509.NewCertPool()
	f.roots.AddCert(f.site.Certificate())
	f.roots.AddCert(f.host.Certificate())
	return f
}

func hostOf(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

// source is a Source for the fixture: its site, its release host as the
// only download host, its key.
func (f *fixture) source() *Source {
	s := &Source{Site: f.site.URL, ReleaseBase: f.host.URL + "/releases/download",
		Hosts: []string{hostOf(f.t, f.host.URL)}, Key: f.pinned, UserAgent: "layerdeck/test"}
	return s.WithTransport(Transport(netx.Dial(), f.roots))
}

// binary is the bytes of release v's file name.
func binary(v, name string) []byte { return []byte("#!binary " + name + " " + v + "\n") }

func sum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// publish signs release v on channel, serves its files on the release
// host, its manifest.json there too, and, with onSite, as the channel's
// manifest on the website.
func (f *fixture) publish(v, channel string, tested []string, onSite bool) release.Manifest {
	f.t.Helper()
	m := release.Manifest{Name: "layerdeck", Version: v, Channel: channel, Files: map[string]string{}, Tested: tested}
	f.mu.Lock()
	for _, name := range release.Assets {
		b := binary(v, name)
		m.Files[name] = sum(b)
		f.files["/releases/download/v"+v+"/"+name] = b
	}
	f.mu.Unlock()
	doc, err := release.Sign(m, f.key, f.pinned)
	if err != nil {
		f.t.Fatal(err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		f.t.Fatal(err)
	}
	f.mu.Lock()
	f.files["/releases/download/v"+v+"/manifest.json"] = raw
	if onSite {
		f.docs["/downloads/layerdeck/"+channel+"/manifest.json"] = raw
	}
	f.mu.Unlock()
	return m
}

func (f *fixture) setSite(path string, body []byte) {
	f.mu.Lock()
	f.docs[path] = body
	f.mu.Unlock()
}

func (f *fixture) setFile(path string, body []byte) {
	f.mu.Lock()
	f.files[path] = body
	f.mu.Unlock()
}

func (f *fixture) sawAuthorization() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, h := range f.headers {
		if h.Get("Authorization") != "" {
			return true
		}
	}
	return false
}

// ownState gives the test a state folder of its own, on every OS.
func ownState(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
}
