package update

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/fsx"
	"github.com/layerdeck/cli/internal/state"
)

// The states of an update, as a health report gives them (the remote
// update contract): checking, downloading, installing and restarting
// while it runs, then one of done, failed, refused and up_to_date.
const (
	StateChecking    = "checking"
	StateDownloading = "downloading"
	StateInstalling  = "installing"
	StateRestarting  = "restarting"
	StateDone        = "done"
	StateFailed      = "failed"
	StateRefused     = "refused"
	StateUpToDate    = "up_to_date"
)

// States is every state, in the order an update goes through them.
var States = []string{StateChecking, StateDownloading, StateInstalling, StateRestarting,
	StateDone, StateFailed, StateRefused, StateUpToDate}

// Ended says whether state is an outcome, not a step.
func Ended(state string) bool {
	switch state {
	case StateDone, StateFailed, StateRefused, StateUpToDate:
		return true
	}
	return false
}

// AttemptName is the file in the state folder that keeps the last update
// the daemon ran, so that the daemon started again with the new binary
// reports it done under the same request id.
const AttemptName = "update-attempt.json"

// Attempt is the last update the daemon ran: the website's request id
// ("" for an automatic one), its state, the versions, a reason code for
// failed and refused, and the error a person reads (kept on this computer,
// never sent). StartedAt is when it started, At when its state last
// changed.
type Attempt struct {
	RequestID string    `json:"request_id"`
	Remote    bool      `json:"remote"`
	State     string    `json:"state"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Error     string    `json:"error,omitempty"`
	StartedAt time.Time `json:"started_at"`
	At        time.Time `json:"at"`
}

// AttemptPath is the attempt file in the state folder.
func AttemptPath() string { return filepath.Join(state.Dir(), AttemptName) }

// ReadAttempt is the last attempt; ok is false when there is none, or it
// cannot be read.
func ReadAttempt() (Attempt, bool) {
	raw, err := os.ReadFile(AttemptPath())
	if err != nil {
		return Attempt{}, false
	}
	var a Attempt
	if json.Unmarshal(raw, &a) != nil || a.State == "" {
		return Attempt{}, false
	}
	return a, true
}

// WriteAttempt saves a, private, in the state folder.
func WriteAttempt(a Attempt) error {
	data, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	if _, err := state.Ensure(); err != nil {
		return err
	}
	return fsx.WriteAtomic(AttemptPath(), append(data, '\n'))
}

// RemoveAttempt removes the attempt file; none is no error.
func RemoveAttempt() error {
	if err := os.Remove(AttemptPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Restarted is the attempt a daemon of version current finds at its
// start: one that was restarting is done when current is its To, and
// failed with restart_failed otherwise. Any other attempt is as it was.
// changed says whether it was restarting.
func Restarted(a Attempt, current string, now time.Time) (Attempt, bool) {
	if a.State != StateRestarting {
		return a, false
	}
	a.At = now.UTC()
	if a.To != "" && Compare(current, a.To) == 0 {
		a.State, a.Reason, a.Error = StateDone, "", ""
		return a, true
	}
	a.State, a.Reason = StateFailed, ReasonRestart
	a.Error = "the daemon started again with " + current + ", not " + a.To
	return a, true
}

// RemoteOf is the part of a the status shows: an update started from the
// website, nil for any other.
func RemoteOf(a Attempt, ok bool) *control.RemoteUpdate {
	if !ok || !a.Remote || a.StartedAt.IsZero() {
		return nil
	}
	return &control.RemoteUpdate{StartedAt: a.StartedAt.UTC().Format(time.RFC3339), State: a.State,
		From: a.From, To: a.To, Error: a.Error}
}
