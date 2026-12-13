package update

import (
	"context"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
)

// autoSetup is a config with auto_update on and the fixture's site, and an
// Auto at version current whose clock the test sets.
func autoSetup(t *testing.T, f *fixture, current string, on bool) (*Auto, *time.Time, string) {
	t.Helper()
	ownState(t)
	t.Cleanup(config.SetPath(filepath.Join(t.TempDir(), config.FileName)))
	if err := config.Save(config.Config{Site: f.site.URL, AutoUpdate: &on}); err != nil {
		t.Fatal(err)
	}
	exe := exeIn(t, "layerdeck")
	now := time.Date(2026, 12, 13, 8, 0, 0, 0, time.UTC)
	a := &Auto{Current: current, Source: func(string) *Source { return f.source() },
		Installer: Installer{Exe: exe, GOOS: "linux", GOARCH: "amd64"}, Now: func() time.Time { return now }}
	return a, &now, exe
}

func (f *fixture) manifestReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.headers)
}

func always() bool { return true }

func TestAutoInstallsANewerReleaseWhenQuiet(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, []string{"linux"}, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.2", true)
	got, err := a.Check(context.Background(), always)
	if err != nil || got != "2.0.0-alpha.3" {
		t.Fatalf("%q %v", got, err)
	}
	if read(t, exe) != string(binary("2.0.0-alpha.3", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", read(t, exe))
	}
	rec, err := ReadRecord()
	if err != nil || rec.Latest != "2.0.0-alpha.3" || rec.Error != "" || len(rec.Tested) != 1 {
		t.Errorf("record %+v %v", rec, err)
	}
}

func TestAutoWaitsForQuietWithoutLookingAgain(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.2", true)
	busy := func() bool { return false }
	for range 3 {
		if got, err := a.Check(context.Background(), busy); got != "" || err != nil {
			t.Fatalf("installed while busy: %q %v", got, err)
		}
	}
	if read(t, exe) != "old binary" || f.manifestReads() != 1 {
		t.Errorf("binary %q after %d requests", read(t, exe), f.manifestReads())
	}
	if got, err := a.Check(context.Background(), always); got != "2.0.0-alpha.3" || err != nil {
		t.Errorf("%q %v", got, err)
	}
}

func TestAutoLooksAtMostEverySixHours(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.2", PreRelease, nil, true)
	a, now, _ := autoSetup(t, f, "2.0.0-alpha.2", true)
	for _, step := range []time.Duration{0, time.Hour, 4*time.Hour + 59*time.Minute} {
		*now = now.Add(step)
		if got, err := a.Check(context.Background(), always); got != "" || err != nil {
			t.Fatalf("%q %v", got, err)
		}
	}
	if n := f.manifestReads(); n != 1 {
		t.Errorf("%d looks within 6 hours", n)
	}
	*now = now.Add(time.Hour)
	if _, err := a.Check(context.Background(), always); err != nil {
		t.Fatal(err)
	}
	if n := f.manifestReads(); n != 2 {
		t.Errorf("%d looks after 6 hours", n)
	}
}

func TestAutoIsOffUnlessTheConfigTurnsItOn(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.2", false)
	if got, err := a.Check(context.Background(), always); got != "" || err != nil || f.manifestReads() != 0 || read(t, exe) != "old binary" {
		t.Errorf("%q %v, %d requests", got, err, f.manifestReads())
	}
}

func TestAutoFindsNoReleaseWithoutAProblem(t *testing.T) {
	f := newFixture(t)
	a, _, _ := autoSetup(t, f, "2.0.0-alpha.2", true)
	if got, err := a.Check(context.Background(), always); got != "" || err != nil {
		t.Errorf("%q %v", got, err)
	}
	rec, err := ReadRecord()
	if err != nil || rec.CheckedAt.IsZero() || rec.Error != "" {
		t.Errorf("record %+v %v", rec, err)
	}
}

// A failed install is recorded, shown as a Problem, and not tried again
// before its time.
func TestAFailedAutoUpdateIsAProblemUntilItsNextTry(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	f.setFile("/releases/download/v2.0.0-alpha.3/layerdeck_linux_amd64", []byte("evil"))
	a, now, exe := autoSetup(t, f, "2.0.0-alpha.2", true)
	_, err := a.Check(context.Background(), always)
	if err == nil || !strings.Contains(err.Error(), "layerdeck 2.0.0-alpha.3 could not be installed") {
		t.Fatalf("err %v", err)
	}
	if read(t, exe) != "old binary" {
		t.Errorf("binary %q", read(t, exe))
	}
	cfg, _ := config.Load()
	st := StatusOf(cfg, "2.0.0-alpha.2")
	p, ok := ProblemOf(st)
	if !ok || p.ID != Failed || !strings.HasPrefix(p.Summary, "an update couldn't be applied: layerdeck 2.0.0-alpha.3 could not be installed") ||
		!strings.Contains(p.Fix, "config set auto_update false") {
		t.Errorf("problem %+v %v", p, ok)
	}
	reads := f.manifestReads()
	*now = now.Add(time.Hour)
	if _, err := a.Check(context.Background(), always); err == nil || f.manifestReads() != reads {
		t.Errorf("tried again within 6 hours: %v", err)
	}
}

func TestTheStatusCarriesTheTestedPlatforms(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, []string{"linux"}, true)
	a, _, _ := autoSetup(t, f, "2.0.0-alpha.3", true)
	cfg, _ := config.Load()
	if st := StatusOf(cfg, "2.0.0-alpha.3"); st.CheckedAt != "" || len(st.Tested) != 0 || st.Notice != "" || !st.AutoUpdate || st.Channel != PreRelease {
		t.Errorf("before a look: %+v", st)
	}
	if _, err := a.Check(context.Background(), always); err != nil {
		t.Fatal(err)
	}
	st := StatusOf(cfg, "2.0.0-alpha.3")
	if st.Latest != "2.0.0-alpha.3" || len(st.Tested) != 1 || st.Tested[0] != "linux" || st.CheckedAt != "2026-12-13T08:00:00Z" {
		t.Errorf("after a look: %+v", st)
	}
	if st.Notice != UntestedNotice([]string{"linux"}, goos()) {
		t.Errorf("notice %q", st.Notice)
	}
}

func goos() string { return runtime.GOOS }

// A release found while the daemon was busy is checked on the website
// again before it is installed, once the find is older than FreshFor:
// a withdrawn one is not installed, and a replaced one gives way to the
// one served now.
func TestAutoReadsTheChannelAgainBeforeInstallingAnOldFind(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	a, now, exe := autoSetup(t, f, "2.0.0-alpha.2", true)
	busy := func() bool { return false }
	if got, err := a.Check(context.Background(), busy); got != "" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	// Withdrawn: the channel serves the running version again.
	f.publish("2.0.0-alpha.2", PreRelease, nil, true)
	*now = now.Add(FreshFor)
	if got, err := a.Check(context.Background(), always); got != "" || err != nil {
		t.Fatalf("installed a withdrawn release: %q %v", got, err)
	}
	if read(t, exe) != "old binary" || f.manifestReads() != 2 {
		t.Errorf("binary %q after %d requests", read(t, exe), f.manifestReads())
	}

	// Replaced: alpha.4 is found, then alpha.5 takes its place.
	f.publish("2.0.0-alpha.4", PreRelease, nil, true)
	*now = now.Add(CheckEvery)
	if got, err := a.Check(context.Background(), busy); got != "" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	f.publish("2.0.0-alpha.5", PreRelease, nil, true)
	*now = now.Add(time.Hour)
	if got, err := a.Check(context.Background(), always); got != "2.0.0-alpha.5" || err != nil {
		t.Errorf("installed %q %v, want 2.0.0-alpha.5", got, err)
	}
}

// A find younger than FreshFor is installed without another request.
func TestAutoInstallsAFreshFindWithoutAskingAgain(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.3", PreRelease, nil, true)
	a, now, _ := autoSetup(t, f, "2.0.0-alpha.2", true)
	if got, _ := a.Check(context.Background(), func() bool { return false }); got != "" {
		t.Fatalf("installed while busy")
	}
	*now = now.Add(FreshFor - time.Second)
	reads := f.manifestReads()
	if got, err := a.Check(context.Background(), always); got != "2.0.0-alpha.3" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	if n := f.manifestReads() - reads; n != 1 { // the binary's download only
		t.Errorf("%d requests to install, want 1 (the download)", n)
	}
}
