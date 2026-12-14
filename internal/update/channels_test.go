package update

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/netx"
	"github.com/layerdeck/cli/internal/release"
	"github.com/layerdeck/cli/internal/style"
)

var lookNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

func rfc(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func command(words ...string) string { return "layerdeck " + strings.Join(words, " ") }

// describe is the Updates lines for a daemon at current following
// followed, with the channels as given.
func describe(current, followed string, auto, daemon bool, checkedAt string, channels ...control.ChannelRelease) Report {
	return Describe(Facts{Status: control.UpdateStatus{AutoUpdate: auto, Channel: followed, CheckedAt: checkedAt,
		Site: "https://www.layerdeck.net", Channels: channels}, Current: current, Daemon: daemon, Now: lookNow, Command: command})
}

func good(channel, latest string) control.ChannelRelease {
	at := rfc(lookNow.Add(-time.Minute))
	return control.ChannelRelease{Channel: channel, Latest: latest, None: latest == "", CheckedAt: at, TriedAt: at}
}

func lines(r Report) []string { return r.Plain() }

func sameLines(t *testing.T, r Report, want ...string) {
	t.Helper()
	got := lines(r)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestANewerReleaseOfTheFollowedChannelSaysWhenItInstalls(t *testing.T) {
	// The daemon looked 2 hours ago: it looks again 4 hours from now, at
	// its next wake-up after that.
	r := describe("2.0.0-alpha.2", PreRelease, true, true, rfc(lookNow.Add(-2*time.Hour)),
		good(PreRelease, "2.0.0-alpha.3"), good(Stable, ""))
	sameLines(t, r, "auto-update on · pre-release channel",
		"pre-release  2.0.0-alpha.3 available · installs within 4h 10m",
		"stable       none published yet")
	if r.Level != style.Warn || r.Lines[0].Level != style.Warn {
		t.Errorf("level %v, line %v: want the attention colour", r.Level, r.Lines[0].Level)
	}
	// Never looked: the daemon's next wake-up.
	r = describe("2.0.0-alpha.2", PreRelease, true, true, "", good(PreRelease, "2.0.0-alpha.3"))
	if got := r.Lines[0].Text; got != "2.0.0-alpha.3 available · installs within 10m" {
		t.Errorf("text %q", got)
	}
	// The longest wait is the daemon's CheckEvery and one wake-up.
	r = describe("2.0.0-alpha.2", PreRelease, true, true, rfc(lookNow), good(PreRelease, "2.0.0-alpha.3"))
	if got := r.Lines[0].Text; got != "2.0.0-alpha.3 available · installs within 6h 10m" {
		t.Errorf("text %q", got)
	}
}

func TestANewerReleaseWithAutoUpdateOffNamesTheCommand(t *testing.T) {
	r := describe("2.0.0-alpha.2", PreRelease, false, true, "", good(PreRelease, "2.0.0-alpha.3"))
	if got := r.Lines[0].Text; got != "2.0.0-alpha.3 available · run layerdeck update" {
		t.Errorf("text %q", got)
	}
	r = describe("2.0.0-alpha.2", PreRelease, true, false, "", good(PreRelease, "2.0.0-alpha.3"))
	if got := r.Lines[0].Text; got != "2.0.0-alpha.3 available · installs once the daemon runs, or run layerdeck update" {
		t.Errorf("text %q", got)
	}
}

func TestTheLatestReleaseSaysLatest(t *testing.T) {
	r := describe("2.0.0-alpha.3", PreRelease, true, true, "", good(PreRelease, "2.0.0-alpha.3"), good(Stable, ""))
	sameLines(t, r, "auto-update on · pre-release channel",
		"pre-release  2.0.0-alpha.3 · latest",
		"stable       none published yet")
	if r.Level != style.Good {
		t.Errorf("level %v, want good", r.Level)
	}
}

func TestAChannelWithNoReleaseSaysNonePublishedYet(t *testing.T) {
	// Before any look too: while StableReleases is false no stable
	// release can exist.
	r := describe("2.0.0-alpha.3", Stable, false, true, "")
	sameLines(t, r, "auto-update off · stable channel",
		"stable       none published yet",
		"pre-release  "+NotChecked)
	if r.Level != style.Info {
		t.Errorf("level %v, want info", r.Level)
	}
}

func TestANewerReleaseOnTheOtherChannelSaysHowToSwitch(t *testing.T) {
	r := describe("2.0.0-alpha.2", Stable, true, true, "", good(Stable, ""), good(PreRelease, "2.0.0-alpha.3"))
	sameLines(t, r, "auto-update on · stable channel",
		"stable       none published yet",
		"pre-release  2.0.0-alpha.3 available · switch with layerdeck config set update_channel pre-release")
	if r.Level != style.Info || r.Lines[1].Level != style.Info {
		t.Errorf("level %v, line %v: the channel not followed needs no attention", r.Level, r.Lines[1].Level)
	}
}

func TestAnUnreachableWebsiteKeepsTheLastAnswer(t *testing.T) {
	pre := good(PreRelease, "2.0.0-alpha.3")
	pre.CheckedAt = rfc(lookNow.Add(-2 * time.Hour))
	pre.TriedAt, pre.Error, pre.Unreachable = rfc(lookNow), "could not read …", true
	r := describe("2.0.0-alpha.3", PreRelease, true, true, "", pre)
	if got := r.Lines[0].Text; got != "couldn't reach www.layerdeck.net · checked 2h ago: 2.0.0-alpha.3 · latest" {
		t.Errorf("text %q", got)
	}
	if !r.Lines[0].Failed || r.Level != style.Good {
		t.Errorf("failed %v, level %v", r.Lines[0].Failed, r.Level)
	}
}

func TestAnUnreachableWebsiteWithNoLastAnswerSaysSo(t *testing.T) {
	down := control.ChannelRelease{Channel: PreRelease, TriedAt: rfc(lookNow), Error: "could not read …", Unreachable: true}
	stable := down
	stable.Channel = Stable
	r := describe("2.0.0-alpha.3", PreRelease, true, true, "", down, stable)
	sameLines(t, r, "auto-update on · pre-release channel",
		"pre-release  couldn't reach www.layerdeck.net",
		"stable       none published yet")
}

func TestARefusedManifestSaysWhy(t *testing.T) {
	bad := control.ChannelRelease{Channel: PreRelease, TriedAt: rfc(lookNow), Error: "the manifest is not trusted"}
	r := describe("2.0.0-alpha.3", PreRelease, true, true, "", bad)
	if got := r.Lines[0].Text; got != "couldn't check: the manifest is not trusted" {
		t.Errorf("text %q", got)
	}
}

// lookSetup is a config with the fixture's site and a state folder of the
// test's own.
func lookSetup(t *testing.T, f *fixture) config.Config {
	t.Helper()
	ownState(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	return config.Config{Site: f.site.URL}
}

func TestLookReadsEveryChannelWithThePinnedKey(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, []string{"linux"}, true)
	cfg := lookSetup(t, f)
	now := func() time.Time { return lookNow }
	l := Look(context.Background(), cfg, func(string) *Source { return f.source() }, now)
	pre, _ := l.Of(PreRelease)
	stable, _ := l.Of(Stable)
	if l.Site != f.site.URL || pre.Latest != "2.0.0-alpha.3" || pre.CheckedAt != rfc(lookNow) || !stable.None || stable.Error != "" {
		t.Errorf("looks %+v", l)
	}
	if f.manifestReads() != 2 {
		t.Errorf("%d reads, want one per channel", f.manifestReads())
	}
	// A manifest signed with another key is refused, and the last good
	// answer kept.
	if err := WriteLooks(l); err != nil {
		t.Fatal(err)
	}
	other := newFixture(t)
	other.publish("2.0.0-alpha.4", PreRelease, nil, true)
	f.setSite("/downloads/layerdeck/pre-release/manifest.json", other.docs["/downloads/layerdeck/pre-release/manifest.json"])
	l = Look(context.Background(), cfg, func(string) *Source { return f.source() }, func() time.Time { return lookNow.Add(time.Hour) })
	pre, _ = l.Of(PreRelease)
	if pre.Latest != "2.0.0-alpha.3" || !strings.Contains(pre.Error, "not trusted") || pre.Unreachable || pre.CheckedAt != rfc(lookNow) {
		t.Errorf("after a refused manifest %+v", pre)
	}
}

func TestLookIfDueAsksOnlyOnceTheLastLookIsOld(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	cfg := lookSetup(t, f)
	src := func(string) *Source { return f.source() }
	at := lookNow
	now := func() time.Time { return at }
	l, asked := LookIfDue(context.Background(), cfg, src, now)
	if !asked {
		t.Fatal("the first look did not ask")
	}
	if err := WriteLooks(l); err != nil {
		t.Fatal(err)
	}
	at = lookNow.Add(LookFor - time.Second)
	if _, asked := LookIfDue(context.Background(), cfg, src, now); asked || f.manifestReads() != 2 {
		t.Errorf("asked again within LookFor (%d reads)", f.manifestReads())
	}
	at = lookNow.Add(LookFor)
	if _, asked := LookIfDue(context.Background(), cfg, src, now); !asked || f.manifestReads() != 4 {
		t.Errorf("did not ask once LookFor passed (%d reads)", f.manifestReads())
	}
	// Another website's look does not count.
	at = lookNow.Add(LookFor + time.Second)
	cfg.Site = "https://elsewhere.example"
	if l := ReadLooks(); !Due(l, cfg.Site, at) {
		t.Error("a look at another website counted")
	}
}

func TestAWebsiteThatIsDownIsUnreachable(t *testing.T) {
	f := newFixture(t)
	cfg := lookSetup(t, f)
	f.site.Close()
	l := Look(context.Background(), cfg, func(string) *Source { return f.source() }, func() time.Time { return lookNow })
	for _, ch := range Channels {
		c, _ := l.Of(ch)
		if !c.Unreachable || c.Error == "" || c.CheckedAt != "" {
			t.Errorf("%s %+v", ch, c)
		}
	}
}

func TestAServerErrorIsUnreachable(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	src := (&Source{Site: srv.URL, Key: "k", UserAgent: "layerdeck/test"}).WithTransport(Transport(netx.Dial(), roots))
	_, err := src.Manifest(context.Background(), PreRelease)
	var down *UnreachableError
	if !errors.As(err, &down) || !strings.Contains(err.Error(), "answered HTTP 502") {
		t.Fatalf("err %v", err)
	}
	l := Noted(Looks{}, srv.URL, PreRelease, release.Manifest{}, err, lookNow)
	if c, _ := l.Of(PreRelease); !c.Unreachable {
		t.Errorf("%+v", c)
	}
}

// Keep never makes the state folder: status runs before anything else
// may have.
func TestKeepNeverMakesTheStateFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "none")
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HOME", dir)
	t.Setenv("LOCALAPPDATA", dir)
	if err := Keep(Looks{Site: "https://x"}); err != nil {
		t.Fatal(err)
	}
	if l := ReadLooks(); l.Site != "" {
		t.Errorf("kept %+v", l)
	}
}
