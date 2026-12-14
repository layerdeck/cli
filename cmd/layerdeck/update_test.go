package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/control/controltest"
	"github.com/layerdeck/cli/internal/hint"
	"github.com/layerdeck/cli/internal/launch"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/update"
	"github.com/layerdeck/cli/internal/version"
)

// releases is a website and a release host in one TLS server on this
// machine, with a release key of the test's own.
type releases struct {
	t      *testing.T
	srv    *httptest.Server
	key    ed25519.PrivateKey
	pinned string
	mu     sync.Mutex
	paths  map[string][]byte
	seen   []string
	hold   chan struct{}
	// A slow host: each release file is sent in chunk bytes every delay,
	// and after stallAt bytes (when not 0) stalled is closed and the
	// rest never comes.
	chunk   int
	delay   time.Duration
	stallAt int
	stalled chan struct{}
	size    int // pad each release file to size bytes
}

func newReleases(t *testing.T) *releases {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	r := &releases{t: t, key: key, pinned: base64.StdEncoding.EncodeToString(pub), paths: map[string][]byte{}}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		body, ok := r.paths[req.URL.Path]
		r.seen = append(r.seen, req.URL.Path)
		hold := r.hold
		r.mu.Unlock()
		if hold != nil { // a website that does not answer
			<-hold
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no_release","message":"No layerdeck release is published on the stable channel yet."}`))
			return
		}
		if r.chunk > 0 && strings.HasPrefix(req.URL.Path, "/gh/") && !strings.HasSuffix(req.URL.Path, "manifest.json") {
			r.trickle(w, req, body)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(r.srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(r.srv.Certificate())
	u, _ := url.Parse(r.srv.URL)
	old := updateSource
	updateSource = func(site string) *update.Source {
		s := &update.Source{Site: site, ReleaseBase: r.srv.URL + "/gh", Hosts: []string{u.Host}, Key: r.pinned, UserAgent: "layerdeck/test"}
		return s.WithTransport(update.Transport(netx.Dial(), roots))
	}
	t.Cleanup(func() { updateSource = old })
	return r
}

// trickle sends body slowly, as a throttled host does.
func (r *releases) trickle(w http.ResponseWriter, req *http.Request, body []byte) {
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for sent := 0; sent < len(body); {
		if r.stallAt > 0 && sent >= r.stallAt {
			close(r.stalled)
			<-req.Context().Done()
			return
		}
		n := min(r.chunk, len(body)-sent)
		if _, err := w.Write(body[sent : sent+n]); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		sent += n
		select {
		case <-time.After(r.delay):
		case <-req.Context().Done():
			return
		}
	}
}

// throttle makes the host send each release file in chunk bytes every
// delay; publish after it.
func (r *releases) throttle(size, chunk int, delay time.Duration) {
	r.size, r.chunk, r.delay = size, chunk, delay
}

// stallAfter makes a download stop coming after n bytes; the channel is
// closed when it does.
func (r *releases) stallAfter(n int) <-chan struct{} {
	r.stallAt, r.stalled = n, make(chan struct{})
	return r.stalled
}

// binary is release v's file name as r serves it.
func (r *releases) binary(v, name string) []byte {
	b := releaseBinary(v, name)
	if len(b) < r.size {
		b = append(b, bytes.Repeat([]byte{'.'}, r.size-len(b))...)
	}
	return b
}

// hang makes the website stop answering until the test ends.
func (r *releases) hang() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.hold = make(chan struct{})
	t := r.t
	hold := r.hold
	t.Cleanup(func() { close(hold) }) // before the server closes: cleanups run last first
}

func releaseBinary(v, name string) []byte { return []byte("binary " + name + " " + v) }

// publish serves release v's files and manifest, and with onChannel also
// as its channel's manifest on the website.
func (r *releases) publish(v string, onChannel bool) {
	r.t.Helper()
	channel, err := release.Channel(v)
	if err != nil {
		r.t.Fatal(err)
	}
	m := release.Manifest{Name: "layerdeck", Version: v, Channel: channel, Files: map[string]string{}, Tested: []string{"linux"}}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range release.Assets {
		b := r.binary(v, name)
		s := sha256.Sum256(b)
		m.Files[name] = hex.EncodeToString(s[:])
		r.paths["/gh/v"+v+"/"+name] = b
	}
	doc, err := release.Sign(m, r.key, r.pinned)
	if err != nil {
		r.t.Fatal(err)
	}
	raw, _ := json.Marshal(doc)
	r.paths["/gh/v"+v+"/manifest.json"] = raw
	if onChannel {
		r.paths["/downloads/layerdeck/"+channel+"/manifest.json"] = raw
	}
}

// manifestReads is how many channel manifests the website served.
func (r *releases) manifestReads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.seen {
		if strings.HasPrefix(p, "/downloads/layerdeck/") {
			n++
		}
	}
	return n
}

func (r *releases) downloads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, p := range r.seen {
		if strings.HasPrefix(p, "/gh/") && !strings.HasSuffix(p, "manifest.json") {
			n++
		}
	}
	return n
}

// updateSetup is a linked config whose site is r's, this binary at
// version v as a file in a temp folder, and this platform as linux/amd64.
func updateSetup(t *testing.T, r *releases, v string, cfg config.Config) (exe, cfgPath string) {
	t.Helper()
	cfgPath, _ = isolate(t)
	t.Cleanup(config.SetPath(cfgPath))
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("HOME", state)
	t.Setenv("LOCALAPPDATA", state)
	cfg.Site = r.srv.URL
	if err := config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	exe = filepath.Join(t.TempDir(), "layerdeck")
	if err := os.WriteFile(exe, []byte("this binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hint.SetProgram(exe))
	oldV, oldOS, oldArch, oldAside := version.Version, updateGOOS, updateGOARCH, updateAside
	version.Version, updateGOOS, updateGOARCH, updateAside = v, "linux", "amd64", false
	t.Cleanup(func() { version.Version, updateGOOS, updateGOARCH, updateAside = oldV, oldOS, oldArch, oldAside })
	return exe, cfgPath
}

func fileText(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestUpdateInstallsTheChannelsNewerRelease(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if got := fileText(t, exe); got != string(releaseBinary("2.0.0-alpha.3", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", got)
	}
	if !strings.Contains(out.String(), "updated "+exe+" from 2.0.0-alpha.2 to 2.0.0-alpha.3") {
		t.Errorf("stdout %q", out.String())
	}
	rec, err := update.ReadRecord()
	if err != nil || rec.Latest != "2.0.0-alpha.3" || rec.Channel != update.PreRelease || !slices.Equal(rec.Tested, []string{"linux"}) {
		t.Errorf("record %+v %v", rec, err)
	}
}

func TestUpdateCheckChangesNothing(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--check"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	want := "layerdeck 2.0.0-alpha.2\n" +
		"auto-update off, pre-release channel\n" +
		"pre-release  2.0.0-alpha.3 available, run " + hint.Command("update") + "\n" +
		"stable       none published yet\n"
	if out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
	if fileText(t, exe) != "this binary" || r.downloads() != 0 {
		t.Errorf("--check changed the binary or downloaded it")
	}
	// What it found is kept for the status screen, status and doctor.
	l := update.ReadLooks()
	if pre, _ := l.Of(update.PreRelease); pre.Latest != "2.0.0-alpha.3" || l.Site != r.srv.URL {
		t.Errorf("looks %+v", l)
	}
}

// --check on the newest says so in the words of the status screen.
func TestUpdateCheckOnTheNewestSaysLatest(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--check"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "pre-release  2.0.0-alpha.3, latest\n") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

// A newer release on the channel not followed says how to switch, with
// the config key that changes the channel.
func TestUpdateCheckNamesANewerReleaseOnTheOtherChannel(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{UpdateChannel: update.Stable})
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--check"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	want := "layerdeck 2.0.0-alpha.2\n" +
		"auto-update off, stable channel\n" +
		"stable       none published yet\n" +
		"pre-release  2.0.0-alpha.3 available, switch with " + hint.Command("config", "set", "update_channel", "pre-release") + "\n"
	if out.String() != want {
		t.Errorf("stdout %q, want %q", out.String(), want)
	}
}

// status shows the same lines, from the look update --check saved, and
// asks the website again only once that look is LookFor old.
func TestStatusShowsEachChannelsNewestRelease(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	if code := run([]string{"update", "--check"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	reads := r.manifestReads()
	var out bytes.Buffer
	run([]string{"status"}, &out, &bytes.Buffer{})
	for _, want := range []string{"Updates   auto-update off, pre-release channel\n",
		"          pre-release  2.0.0-alpha.3 available, run " + hint.Command("update") + "\n",
		"          stable       none published yet\n"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, out.String())
		}
	}
	if r.manifestReads() != reads {
		t.Errorf("status asked the website again within %s", update.LookFor)
	}
	st, _ := statusJSON(t)
	if pre, _ := (update.Looks{Channels: st.Update.Channels}).Of(update.PreRelease); len(st.Update.Channels) != 2 || pre.Latest != "2.0.0-alpha.3" {
		t.Errorf("status --json channels %+v", st.Update.Channels)
	}
	old := timeNow
	timeNow = func() time.Time { return time.Now().Add(update.LookFor) }
	t.Cleanup(func() { timeNow = old })
	run([]string{"status"}, &bytes.Buffer{}, &bytes.Buffer{})
	if r.manifestReads() != reads+2 {
		t.Errorf("status read %d manifests once the look was old, want both channels", r.manifestReads()-reads)
	}
}

// A website that does not answer keeps the last good answer, with when it
// was read.
func TestStatusKeepsTheLastAnswerWhenTheWebsiteIsDown(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	if code := run([]string{"update", "--check"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	// The look was two hours ago, and the website is down now.
	l := update.ReadLooks()
	for i := range l.Channels {
		earlier := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
		l.Channels[i].CheckedAt, l.Channels[i].TriedAt = earlier, earlier
	}
	if err := update.WriteLooks(l); err != nil {
		t.Fatal(err)
	}
	r.srv.Close()
	var out bytes.Buffer
	run([]string{"status"}, &out, &bytes.Buffer{})
	host := strings.TrimPrefix(r.srv.URL, "https://")
	if want := "pre-release  couldn't reach " + host + ", checked 2h ago: 2.0.0-alpha.3, latest\n"; !strings.Contains(out.String(), want) {
		t.Errorf("status lacks %q:\n%s", want, out.String())
	}
}

func TestUpdateOnTheNewestSaysSo(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "is the newest on the pre-release channel. Nothing to do") {
		t.Errorf("exit %d, stdout %q, stderr %q", code, out.String(), errOut.String())
	}
}

func TestADowngradeNeedsItsFlag(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.1", false)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--to", "2.0.0-alpha.1"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(out.String(), "older than this layerdeck 2.0.0-alpha.3. Nothing was changed") ||
		!strings.Contains(out.String(), hint.Command("update", "--to", "2.0.0-alpha.1", "--allow-downgrade")) || fileText(t, exe) != "this binary" {
		t.Errorf("stdout %q", out.String())
	}
	out.Reset()
	if code := run([]string{"update", "--to", "2.0.0-alpha.1", "--allow-downgrade"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if fileText(t, exe) != string(releaseBinary("2.0.0-alpha.1", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", fileText(t, exe))
	}
}

func TestUpdateChannelIsSavedInTheConfig(t *testing.T) {
	r := newReleases(t)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	var out, errOut bytes.Buffer
	// --check changes nothing, the channel included; a channel with no
	// release yet is not a failure.
	if code := run([]string{"update", "--channel", "stable", "--check"}, &out, &errOut); code != 0 {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
	if !strings.Contains(out.String(), "stable       none published yet") {
		t.Errorf("stdout %q", out.String())
	}
	if cfg, err := config.Load(); err != nil || cfg.UpdateChannel != "" {
		t.Errorf("--check saved update_channel %q %v", cfg.UpdateChannel, err)
	}
	if code := run([]string{"update", "--channel", "stable"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	cfg, err := config.Load()
	if err != nil || cfg.UpdateChannel != "stable" {
		t.Errorf("update_channel %q %v", cfg.UpdateChannel, err)
	}
	if code := run([]string{"update", "--channel", "nightly"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), `there is no "nightly" channel`) {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
}

func TestUpdateNeverReplacesAPackageManagersBinary(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	if err := os.Chmod(exe, 0o555); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 1 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(errOut.String(), "2.0.0-alpha.3 is available, but "+exe+" is read-only") || r.downloads() != 0 {
		t.Errorf("stderr %q, %d downloads", errOut.String(), r.downloads())
	}
}

// restartTimings makes update ask the fake daemon at once, and wait
// grace for it beyond the daemon's own wait.
func restartTimings(t *testing.T, grace time.Duration) {
	t.Helper()
	oldGrace, oldPoll := restartGrace, restartPoll
	restartGrace, restartPoll = grace, 0
	t.Cleanup(func() { restartGrace, restartPoll = oldGrace, oldPoll })
}

// update restarts a daemon that runs the binary it replaced, and judges
// the restart by the version the restarted daemon reports.
func TestUpdateTellsARunningDaemonToRestart(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, time.Minute)
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Executable: exe, Version: "2.0.0-alpha.2", WaitSeconds: 120},
		control.Status{Version: "2.0.0-alpha.3", RunID: "run-2", Executable: exe})
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	if !slices.Equal(fake.Steps(), []string{"restart"}) ||
		!strings.Contains(out.String(), "the daemon restarts once no print event waits in memory and the outbox is not sending, within 2m0s") ||
		!strings.Contains(out.String(), "the daemon runs 2.0.0-alpha.3 now") {
		t.Errorf("steps %v, stdout %q", fake.Steps(), out.String())
	}
}

// A daemon that comes back with another version, or does not come back,
// is a failure that names its fix.
func TestUpdateFailsWhenTheDaemonDoesNotRunTheNewVersion(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	exe, _ := updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, time.Minute) // ends once the fake reports its new run
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: exe})
	fake.OnRestart(control.RestartInfo{Now: true}, control.Status{Version: "2.0.0-alpha.2", RunID: "run-2", Executable: exe})
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "the daemon started again but runs 2.0.0-alpha.2, not 2.0.0-alpha.3. Restart it with: "+hint.Command("service", "restart")) {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}

	r.publish("2.0.0-alpha.4", true)
	restartGrace = 0 // the fake never reports a new run
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.3", RunID: "run-3", Executable: exe})
	fake.OnRestart(control.RestartInfo{Now: true}, control.Status{Version: "2.0.0-alpha.3", RunID: "run-3", Executable: exe})
	errOut.Reset()
	if code := run([]string{"update"}, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "the daemon has not started again with 2.0.0-alpha.4 within 0s: it still runs 2.0.0-alpha.3") {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
}

// A daemon that runs another binary is not restarted: update says which
// binary it runs and how to update that one.
func TestUpdateLeavesADaemonOfAnotherBinaryAlone(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.2", config.Config{})
	restartTimings(t, 0)
	other := filepath.Join(t.TempDir(), "bin", "layerdeck")
	fake := controltest.Start(t)
	fake.SetStatus(control.Status{Version: "2.0.0-alpha.2", RunID: "run-1", Executable: other})
	var out, errOut bytes.Buffer
	if code := run([]string{"update"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d, stderr %q", code, errOut.String())
	}
	restore := hint.SetProgram(other)
	want := hint.Command("update")
	restore()
	if len(fake.Steps()) != 0 || !strings.Contains(out.String(), "the running daemon runs "+other+", not ") ||
		!strings.Contains(out.String(), "Update that binary with: "+want) {
		t.Errorf("steps %v, stdout %q", fake.Steps(), out.String())
	}
}

func TestASelfHostedServerNeedsItsWebsite(t *testing.T) {
	cfg, _ := isolate(t)
	t.Cleanup(config.SetPath(cfg))
	if err := config.Save(config.Config{Server: "https://api.self.example"}); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"update", "--check"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "the website of https://api.self.example is not known") {
		t.Errorf("exit %d, stderr %q", code, errOut.String())
	}
}

// layerdeck run, stopped for an update, puts the new binary in its own
// place on Linux and macOS.
func TestTheDaemonExecutesTheUpdatedBinary(t *testing.T) {
	isolate(t)
	exe := filepath.Join(t.TempDir(), "layerdeck")
	t.Cleanup(hint.SetProgram(exe))
	var got []string
	old := execSelf
	execSelf = func(path string, argv, _ []string) error {
		got = append([]string{path}, argv...)
		return errors.New("exec refused")
	}
	t.Cleanup(func() { execSelf = old })
	var errOut bytes.Buffer
	code := restartDaemon([]string{"layerdeck", "run", "--config", "c.json"}, nil, &errOut)
	if runtime.GOOS == "windows" {
		if code != launch.RestartExitCode || got != nil {
			t.Errorf("exit %d, exec %q", code, got)
		}
		return
	}
	if code != 1 || !slices.Equal(got, []string{exe, "layerdeck", "run", "--config", "c.json"}) ||
		!strings.Contains(errOut.String(), "could not start the updated "+exe+" (exec refused)") {
		t.Errorf("exit %d, exec %q, stderr %q", code, got, errOut.String())
	}
}

// status --json carries what the last look at the channel found, the
// tested list included, for the status screen's untested-platform line.
func TestStatusJSONCarriesTheTestedPlatforms(t *testing.T) {
	r := newReleases(t)
	r.publish("2.0.0-alpha.3", true)
	updateSetup(t, r, "2.0.0-alpha.3", config.Config{})
	if code := run([]string{"update", "--check"}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	st, _ := statusJSON(t)
	if st.Update.Latest != "2.0.0-alpha.3" || !slices.Equal(st.Update.Tested, []string{"linux"}) || st.Update.Channel != "pre-release" || st.Update.AutoUpdate {
		t.Errorf("update %+v", st.Update)
	}
}
