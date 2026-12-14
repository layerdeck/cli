package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
	"testing"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/release"
)

func TestTheChannelsManifestIsCheckedWithThePinnedKey(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, []string{"linux"}, true)
	m, err := f.source().Manifest(context.Background(), PreRelease)
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != "2.0.0-alpha.3" || !reflect.DeepEqual(m.Tested, []string{"linux"}) {
		t.Errorf("manifest %+v", m)
	}
	if f.sawAuthorization() {
		t.Error("a request carried an Authorization header")
	}
}

func TestAManifestSignedWithAnotherKeyIsRefused(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	other, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s := f.source()
	s.Key = base64.StdEncoding.EncodeToString(other)
	if _, err := s.Manifest(context.Background(), PreRelease); err == nil || !strings.Contains(err.Error(), "not trusted") {
		t.Errorf("err %v", err)
	}
}

func TestAManifestOfAnotherChannelOrVersionIsRefused(t *testing.T) {
	f := newFixture(t)
	// The stable route serves a pre-release manifest.
	f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	raw := f.files["/releases/download/v2.0.0-alpha.3/manifest.json"]
	f.setSite("/downloads/layerdeck/stable/manifest.json", raw)
	if _, err := f.source().Manifest(context.Background(), Stable); err == nil || !strings.Contains(err.Error(), "signed for the pre-release channel") {
		t.Errorf("err %v", err)
	}
	// The outer version, which the signature does not cover, differs.
	var doc release.Doc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Version = "9.9.9"
	changed, _ := json.Marshal(doc)
	f.setSite("/downloads/layerdeck/pre-release/manifest.json", changed)
	if _, err := f.source().Manifest(context.Background(), PreRelease); err == nil || !strings.Contains(err.Error(), "says 9.9.9") {
		t.Errorf("err %v", err)
	}
}

func TestAChannelWithNoReleaseSaysSoInTheServersWords(t *testing.T) {
	f := newFixture(t)
	_, err := f.source().Manifest(context.Background(), PreRelease)
	var none *NoReleaseError
	if !errors.As(err, &none) || err.Error() != "No layerdeck release is published on the pre-release channel yet." {
		t.Errorf("err %v", err)
	}
	if _, err := f.source().Manifest(context.Background(), "nightly"); err == nil || !strings.Contains(err.Error(), "Use stable or pre-release") {
		t.Errorf("err %v", err)
	}
}

func TestAPlainHTTPWebsiteIsRefusedUnlessItIsThisMachine(t *testing.T) {
	s := &Source{Site: "http://www.example.com", Key: "k"}
	if _, err := s.Manifest(context.Background(), Stable); err == nil || !strings.Contains(err.Error(), "cannot be used") {
		t.Errorf("err %v", err)
	}
}

func TestADownloadIsCheckedAgainstTheManifest(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	name := "layerdeck_linux_amd64"
	var buf bytes.Buffer
	if err := f.source().Download(context.Background(), m.Version, name, m.Files[name], &buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), binary(m.Version, name)) {
		t.Errorf("downloaded %q", buf.String())
	}
	f.setFile("/releases/download/v"+m.Version+"/"+name, []byte("tampered"))
	if err := f.source().Download(context.Background(), m.Version, name, m.Files[name], io.Discard); err == nil || !strings.Contains(err.Error(), "does not match the signed manifest") {
		t.Errorf("err %v", err)
	}
	if f.sawAuthorization() {
		t.Error("a download carried an Authorization header")
	}
}

func TestADownloadLargerThanTheCapIsRefused(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	name := "layerdeck_linux_amd64"
	big := bytes.Repeat([]byte("x"), 2<<20+1)
	f.setFile("/releases/download/v"+m.Version+"/"+name, big)
	s := f.source()
	s.MaxSize = 2 << 20
	if err := s.Download(context.Background(), m.Version, name, sum(big), io.Discard); err == nil || !strings.Contains(err.Error(), "larger than 2 MB") {
		t.Errorf("err %v", err)
	}
}

// redirector answers every request with a redirect to to.
func redirector(t *testing.T, f *fixture, to func(r *http.Request) string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.headers = append(f.headers, r.Header.Clone())
		f.mu.Unlock()
		http.Redirect(w, r, to(r), http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	f.roots.AddCert(srv.Certificate())
	return srv
}

func TestADownloadFollowsRedirectsOnlyToTheReleaseHosts(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	name := "layerdeck_linux_amd64"
	// GitHub's own hop: the release base redirects to the file host.
	base := redirector(t, f, func(r *http.Request) string { return f.host.URL + r.URL.Path })
	s := f.source()
	s.ReleaseBase = base.URL + "/releases/download"
	s.Hosts = []string{hostOf(t, base.URL), hostOf(t, f.host.URL)}
	if err := s.Download(context.Background(), m.Version, name, m.Files[name], io.Discard); err != nil {
		t.Fatalf("a redirect between release hosts: %v", err)
	}
	// The file host is not a release host: refused.
	s.Hosts = []string{hostOf(t, base.URL)}
	if err := s.Download(context.Background(), m.Version, name, m.Files[name], io.Discard); err == nil || !strings.Contains(err.Error(), "not one of GitHub's release hosts") {
		t.Errorf("a redirect to another host: %v", err)
	}
	// A redirect to plain http is refused, whatever the host.
	plain := redirector(t, f, func(r *http.Request) string { return "http://" + hostOf(t, f.host.URL) + r.URL.Path })
	s.ReleaseBase = plain.URL + "/releases/download"
	s.Hosts = []string{hostOf(t, plain.URL), hostOf(t, f.host.URL)}
	if err := s.Download(context.Background(), m.Version, name, m.Files[name], io.Discard); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("a redirect to http: %v", err)
	}
	// A release base that is not https is refused before anything is sent.
	s.ReleaseBase = "http://" + hostOf(t, f.host.URL) + "/releases/download"
	if err := s.Download(context.Background(), m.Version, name, m.Files[name], io.Discard); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Errorf("an http release base: %v", err)
	}
	if f.sawAuthorization() {
		t.Error("a request carried an Authorization header")
	}
}

func TestAReleasesOwnManifestIsCheckedForItsTag(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.2", PreRelease, nil, false)
	m, err := f.source().ReleaseManifest(context.Background(), "2.0.0-alpha.2")
	if err != nil || m.Version != "2.0.0-alpha.2" {
		t.Fatalf("%+v %v", m, err)
	}
	// Served under another tag, it is refused.
	f.setFile("/releases/download/v2.0.0-alpha.9/manifest.json", f.files["/releases/download/v2.0.0-alpha.2/manifest.json"])
	if _, err := f.source().ReleaseManifest(context.Background(), "2.0.0-alpha.9"); err == nil || !strings.Contains(err.Error(), "not for the tag") {
		t.Errorf("err %v", err)
	}
	if _, err := f.source().ReleaseManifest(context.Background(), "2.0.0-alpha.7"); err == nil || !strings.Contains(err.Error(), "there is no layerdeck release 2.0.0-alpha.7") {
		t.Errorf("err %v", err)
	}
}

func TestAssetNamesAreTheReleaseFiles(t *testing.T) {
	for _, c := range []struct{ goos, goarch, want string }{
		{"linux", "amd64", "layerdeck_linux_amd64"},
		{"linux", "arm", "layerdeck_linux_arm"},
		{"darwin", "arm64", "layerdeck_darwin_arm64"},
		{"windows", "amd64", "layerdeck_windows_amd64.exe"},
	} {
		if got, err := AssetName(c.goos, c.goarch); err != nil || got != c.want {
			t.Errorf("%s/%s: %q %v", c.goos, c.goarch, got, err)
		}
	}
	if _, err := AssetName("freebsd", "amd64"); err == nil || !strings.Contains(err.Error(), "Build it from source") {
		t.Errorf("err %v", err)
	}
	targets, err := Targets(filepath.Join("C:", "apps", "layerdeck.exe"), "windows", "amd64")
	if err != nil || len(targets) != 2 || targets[1].Asset != BgAsset || filepath.Base(targets[1].Path) != BgName {
		t.Errorf("windows targets %+v %v", targets, err)
	}
}

// exeIn is a fake installed binary in a temp folder.
func exeIn(t *testing.T, name string) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "my apps", name)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestInstallReplacesTheBinaryWithTheCheckedRelease(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	exe := exeIn(t, "layerdeck")
	in := Installer{Exe: exe, GOOS: "linux", GOARCH: "arm64"}
	if err := in.Install(context.Background(), f.source(), m); err != nil {
		t.Fatal(err)
	}
	if got := read(t, exe); got != string(binary(m.Version, "layerdeck_linux_arm64")) {
		t.Errorf("binary %q", got)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(exe); err != nil || fi.Mode().Perm()&0o100 == 0 {
			t.Errorf("not executable: %v %v", fi.Mode(), err)
		}
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}

// The Windows way, run here on any OS: each binary is renamed to .old,
// the new one moved in, and the launcher replaced too.
func TestInstallRenamesTheWindowsBinariesAside(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	exe := exeIn(t, "layerdeck.exe")
	bg := filepath.Join(filepath.Dir(exe), BgName)
	if err := os.WriteFile(bg, []byte("old launcher"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe+OldSuffix, []byte("older still"), 0o755); err != nil {
		t.Fatal(err)
	}
	in := Installer{Exe: exe, GOOS: "windows", GOARCH: "amd64", Aside: true}
	if err := in.Install(context.Background(), f.source(), m); err != nil {
		t.Fatal(err)
	}
	if read(t, exe) != string(binary(m.Version, "layerdeck_windows_amd64.exe")) || read(t, bg) != string(binary(m.Version, BgAsset)) {
		t.Errorf("not replaced: %q %q", read(t, exe), read(t, bg))
	}
	if read(t, exe+OldSuffix) != "old binary" || read(t, bg+OldSuffix) != "old launcher" {
		t.Errorf("the old binaries are not kept aside")
	}
	RemoveOld(exe)
	for _, p := range []string{exe + OldSuffix, bg + OldSuffix} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still there: %v", p, err)
		}
	}
}

func TestAFailedMoveInPutsTheOldBinaryBack(t *testing.T) {
	exe := exeIn(t, "layerdeck.exe")
	staged := filepath.Join(filepath.Dir(exe), ".layerdeck-update-1")
	if err := os.WriteFile(staged, []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := renameFile
	renameFile = func(from, to string) error {
		if from == staged {
			return errors.New("access denied")
		}
		return old(from, to)
	}
	t.Cleanup(func() { renameFile = old })
	err := Swap([]Target{{Path: exe, Asset: "layerdeck_windows_amd64.exe"}}, []string{staged}, true)
	if err == nil || !strings.Contains(err.Error(), "the old version is back in place") {
		t.Errorf("err %v", err)
	}
	if read(t, exe) != "old binary" {
		t.Errorf("binary %q", read(t, exe))
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the staged file is left: %v", err)
	}
}

func TestATamperedDownloadLeavesTheBinaryAlone(t *testing.T) {
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	f.setFile("/releases/download/v"+m.Version+"/layerdeck_linux_amd64", []byte("evil"))
	exe := exeIn(t, "layerdeck")
	in := Installer{Exe: exe, GOOS: "linux", GOARCH: "amd64"}
	if err := in.Install(context.Background(), f.source(), m); err == nil {
		t.Fatal("installed a file that does not match the manifest")
	}
	if read(t, exe) != "old binary" {
		t.Errorf("binary %q", read(t, exe))
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}

func TestAPackageManagersBinaryIsNeverReplaced(t *testing.T) {
	if why := Managed("/nix/store/abc-layerdeck-2.0.0/bin/layerdeck"); !strings.Contains(why, "Nix updates it") {
		t.Errorf("nix: %q", why)
	}
	if why := Managed("/opt/homebrew/Cellar/layerdeck/2.0.0/bin/layerdeck"); !strings.Contains(why, "brew upgrade layerdeck") {
		t.Errorf("brew: %q", why)
	}
	exe := exeIn(t, "layerdeck")
	if why := Managed(exe); why != "" {
		t.Errorf("a binary of this user's: %q", why)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if err := os.Chmod(exe, 0o555); err != nil {
		t.Fatal(err)
	}
	if why := Managed(exe); !strings.Contains(why, "read-only") {
		t.Errorf("read-only: %q", why)
	}
	f := newFixture(t)
	m := f.publish("2.0.0-alpha.3", PreRelease, nil, false)
	err := Installer{Exe: exe, GOOS: "linux", GOARCH: "amd64"}.Install(context.Background(), f.source(), m)
	var managed *ManagedError
	if !errors.As(err, &managed) {
		t.Errorf("err %v", err)
	}
	if len(f.headers) != 0 {
		t.Errorf("downloaded for a binary it must not replace: %d requests", len(f.headers))
	}
}

func TestTheWebsiteIsTheLinkedOneOrThePublicOne(t *testing.T) {
	if site, err := Site(config.Config{Site: "https://web.example"}); err != nil || site != "https://web.example" {
		t.Errorf("%q %v", site, err)
	}
	if site, err := Site(config.Config{}); err != nil || site != DefaultSite {
		t.Errorf("%q %v", site, err)
	}
	if _, err := Site(config.Config{Server: "https://api.self.example"}); err == nil || !strings.Contains(err.Error(), "config set site https://WEBSITE") {
		t.Errorf("err %v", err)
	}
}

func TestTheDefaultChannelIsThisVersions(t *testing.T) {
	for v, want := range map[string]string{"2.0.0-alpha.3": PreRelease, "2.0.0": Stable, "dev": PreRelease} {
		if got := DefaultChannel(v); got != want {
			t.Errorf("%s: %s, want %s", v, got, want)
		}
	}
	if got := ChannelOf(config.Config{UpdateChannel: Stable}, "2.0.0-alpha.3"); got != Stable {
		t.Errorf("configured: %s", got)
	}
}

func TestTheUntestedNoticeUsesTheSpecsWords(t *testing.T) {
	if got := UntestedNotice([]string{"linux"}, "darwin"); got != "Not yet tested on a real Mac. It may not work. Please report what happens." {
		t.Errorf("darwin: %q", got)
	}
	if got := UntestedNotice([]string{"linux"}, "windows"); !strings.HasPrefix(got, "Not yet tested on a real Windows PC.") {
		t.Errorf("windows: %q", got)
	}
	if got := UntestedNotice([]string{"linux"}, "linux"); got != "" {
		t.Errorf("linux: %q", got)
	}
}

func TestVersionsCompareAsSemVer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2.0.0-alpha.10", "2.0.0-alpha.9", 1},
		{"2.0.0", "2.0.0-rc.1", 1},
		{"2.0.0-alpha.1", "2.0.0-alpha.1", 0},
		{"2.0.0-alpha.1", "dev", 1},
		{"2.0.0-alpha.1", "2.0.0-beta", -1},
	} {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%s, %s) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}
