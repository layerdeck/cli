package update

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/style"
)

// steps records each step an install reports.
type steps struct{ got []string }

func (s *steps) step(state, to string) { s.got = append(s.got, state+" "+to) }

// The website's Update installs the channel's newest signed release at
// once, with each step reported, whatever auto_update says.
func TestInstallNowInstallsTheChannelsSignedRelease(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.6", PreRelease, []string{"linux"}, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.5", false)
	var s steps
	got, err := a.InstallNow(context.Background(), s.step)
	if err != nil || got != "2.0.0-alpha.6" {
		t.Fatalf("%q %v", got, err)
	}
	if read(t, exe) != string(binary("2.0.0-alpha.6", "layerdeck_linux_amd64")) {
		t.Errorf("binary %q", read(t, exe))
	}
	want := []string{"checking ", "downloading 2.0.0-alpha.6", "installing 2.0.0-alpha.6"}
	if !slices.Equal(s.got, want) {
		t.Errorf("steps %q, want %q", s.got, want)
	}
	// Asked again before the restart: nothing is downloaded twice.
	reads := f.manifestReads()
	if got, err := a.InstallNow(context.Background(), nil); got != "2.0.0-alpha.6" || err != nil || f.manifestReads() != reads+1 {
		t.Errorf("again: %q %v", got, err)
	}
}

func TestInstallNowOnTheNewestInstallsNothing(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.5", PreRelease, nil, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.6", true)
	got, err := a.InstallNow(context.Background(), nil)
	if err != nil || got != "" || read(t, exe) != "old binary" {
		t.Errorf("%q %v, binary %q: an older release is never installed", got, err, read(t, exe))
	}
}

// A manifest that does not check out with the pinned key fails with
// signature_mismatch, and nothing is replaced.
func TestInstallNowRefusesAManifestOfAnotherKey(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.6", PreRelease, nil, true)
	a, _, exe := autoSetup(t, f, "2.0.0-alpha.5", true)
	other := newFixture(t)
	a.Source = func(string) *Source {
		s := f.source()
		s.Key = other.pinned
		return s
	}
	_, err := a.InstallNow(context.Background(), nil)
	if Reason(err) != ReasonSignature || read(t, exe) != "old binary" {
		t.Errorf("reason %q (%v), binary %q", Reason(err), err, read(t, exe))
	}
}

func TestReasonsAreCodes(t *testing.T) {
	for err, want := range map[error]string{
		nil:                             "",
		&ManagedError{Why: "Nix"}:       ReasonManaged,
		&ChecksumError{errors.New("x")}: ReasonChecksum,
		&ReasonError{ReasonDownload, &ChecksumError{errors.New("x")}}: ReasonChecksum,
		&ReasonError{ReasonDownload, errors.New("reset")}:             ReasonDownload,
		&UnreachableError{errors.New("dns")}:                          ReasonUnreachable,
		context.Canceled:                                              ReasonStopped,
		errors.New("anything else"):                                   ReasonOther,
	} {
		if got := Reason(err); got != want {
			t.Errorf("Reason(%v) = %q, want %q", err, got, want)
		}
	}
}

// A release event's hint makes a look read the manifest now, past the
// six hours, but the version installed is the signed manifest's, never
// the hint's.
func TestAHintLooksNowAndInstallsOnlyTheSignedVersion(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.5", PreRelease, nil, true)
	a, now, exe := autoSetup(t, f, "2.0.0-alpha.5", true)
	if got, err := a.Check(context.Background(), always); got != "" || err != nil {
		t.Fatalf("%q %v", got, err)
	}
	f.publish("2.0.0-alpha.6", PreRelease, nil, true)
	*now = now.Add(time.Hour)
	if got, err := a.Check(context.Background(), always); got != "" || err != nil || f.manifestReads() != 1 {
		t.Fatalf("looked again within six hours without a hint: %q %v", got, err)
	}
	got, err := a.Run(context.Background(), LookOptions{Quiet: always, Hint: "2.0.0-alpha.9"})
	if err != nil || got != "2.0.0-alpha.6" || read(t, exe) != string(binary("2.0.0-alpha.6", "layerdeck_linux_amd64")) {
		t.Errorf("%q %v, binary %q", got, err, read(t, exe))
	}
}

// A hint the last look already found reads nothing again.
func TestAHintOfAVersionAlreadyFoundReadsNothing(t *testing.T) {
	f := newFixture(t)
	f.publish("2.0.0-alpha.5", PreRelease, nil, true)
	a, _, _ := autoSetup(t, f, "2.0.0-alpha.5", true)
	if _, err := a.Check(context.Background(), always); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Run(context.Background(), LookOptions{Quiet: always, Hint: "2.0.0-alpha.5"}); err != nil || f.manifestReads() != 1 {
		t.Errorf("%v after %d reads", err, f.manifestReads())
	}
}

// The request id of an update started from the website outlives the
// restart: the new daemon finds it restarting and reports it done.
func TestTheAttemptOutlivesTheRestart(t *testing.T) {
	ownState(t)
	start := time.Date(2026, 12, 14, 16, 2, 0, 0, time.UTC)
	const id = "7f1c2f0e-3b7a-4f7e-9a51-0d1d2c3b4a59"
	if err := WriteAttempt(Attempt{RequestID: id, Remote: true, State: StateRestarting, From: "2.0.0-alpha.5",
		To: "2.0.0-alpha.6", StartedAt: start, At: start}); err != nil {
		t.Fatal(err)
	}
	a, ok := ReadAttempt()
	if !ok {
		t.Fatal("no attempt read back")
	}
	done, changed := Restarted(a, "2.0.0-alpha.6", start.Add(time.Minute))
	if !changed || done.State != StateDone || done.RequestID != id || done.To != "2.0.0-alpha.6" || done.Reason != "" {
		t.Errorf("restarted %+v", done)
	}
	failed, _ := Restarted(a, "2.0.0-alpha.5", start.Add(time.Minute))
	if failed.State != StateFailed || failed.Reason != ReasonRestart || failed.RequestID != id {
		t.Errorf("an old binary again: %+v", failed)
	}
	if same, changed := Restarted(done, "2.0.0-alpha.6", start); changed || same != done {
		t.Errorf("a done attempt changed: %+v", same)
	}
}

// The Updates line says when an update was started from the website, and
// how it went.
func TestTheUpdatesLineNamesAnUpdateFromTheWebsite(t *testing.T) {
	now := time.Date(2026, 12, 14, 16, 5, 0, 0, time.Local)
	started := time.Date(2026, 12, 14, 16, 2, 0, 0, time.Local).UTC().Format(time.RFC3339)
	for _, c := range []struct {
		remote control.RemoteUpdate
		want   string
		level  style.Level
	}{
		{control.RemoteUpdate{State: StateDownloading, To: "2.0.0-alpha.6"}, "Update started from the website at 16:02, downloading 2.0.0-alpha.6", style.Info},
		{control.RemoteUpdate{State: StateDone, To: "2.0.0-alpha.6"}, "Update started from the website at 16:02, now 2.0.0-alpha.6", style.Good},
		{control.RemoteUpdate{State: StateFailed, Error: "disk full"}, "Update started from the website at 16:02, failed: disk full", style.Bad},
		{control.RemoteUpdate{State: StateRefused}, "Update asked for from the website at 16:02 was refused, remote_update is off. Turn it on with layerdeck config set remote_update true", style.Warn},
	} {
		c.remote.StartedAt = started
		r := Describe(Facts{Status: control.UpdateStatus{Channel: PreRelease, Remote: &c.remote}, Current: "2.0.0-alpha.5",
			Now: now, Command: func(w ...string) string { return "layerdeck " + strings.Join(w, " ") }})
		if r.Remote != c.want || r.RemoteLevel != c.level {
			t.Errorf("%s: %q (%v), want %q", c.remote.State, r.Remote, r.RemoteLevel, c.want)
		}
		if plain := r.Plain(); len(plain) < 2 || plain[1] != c.want {
			t.Errorf("plain %q", plain)
		}
	}
	old := control.RemoteUpdate{StartedAt: started, State: StateDone, To: "2.0.0-alpha.6"}
	if r := Describe(Facts{Status: control.UpdateStatus{Remote: &old}, Now: now.Add(25 * time.Hour)}); r.Remote != "" {
		t.Errorf("a day old: %q", r.Remote)
	}
}

// Only an update from the website reaches the status.
func TestStatusCarriesOnlyARemoteAttempt(t *testing.T) {
	ownState(t)
	t.Cleanup(config.SetPath(t.TempDir() + "/config.v2.json"))
	at := time.Date(2026, 12, 14, 16, 2, 0, 0, time.UTC)
	if err := WriteAttempt(Attempt{State: StateDone, To: "2.0.0-alpha.6", StartedAt: at, At: at}); err != nil {
		t.Fatal(err)
	}
	if st := StatusOf(config.Config{}, "2.0.0-alpha.6"); st.Remote != nil {
		t.Errorf("an automatic update shown as remote: %+v", st.Remote)
	}
	if err := WriteAttempt(Attempt{Remote: true, RequestID: "x", State: StateDone, To: "2.0.0-alpha.6", StartedAt: at, At: at}); err != nil {
		t.Fatal(err)
	}
	if st := StatusOf(config.Config{}, "2.0.0-alpha.6"); st.Remote == nil || st.Remote.StartedAt != "2026-12-14T16:02:00Z" || st.Remote.State != StateDone {
		t.Errorf("remote %+v", st.Remote)
	}
}
