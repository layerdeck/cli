package update

import (
	"runtime"
	"time"

	"github.com/layerdeck/cli/internal/config"
	"github.com/layerdeck/cli/internal/control"
	"github.com/layerdeck/cli/internal/hint"
)

// Failed is the Problem ID of an update the daemon could not find or
// install.
const Failed = "update_failed"

// StatusOf is the update part of the status for cfg: the setting, the
// channel, what the record says of that channel, and the last look at
// every channel (Looks).
func StatusOf(cfg config.Config, current string) control.UpdateStatus {
	st := control.UpdateStatus{AutoUpdate: cfg.AutoUpdate != nil && *cfg.AutoUpdate,
		Channel: ChannelOf(cfg, current), Tested: []string{}}
	st = WithLooks(st, cfg)
	st.Remote = RemoteOf(ReadAttempt())
	rec, err := ReadRecord()
	if err != nil {
		st.Error = err.Error()
		return st
	}
	if rec.Channel != st.Channel || rec.CheckedAt.IsZero() {
		return st
	}
	st.CheckedAt = rec.CheckedAt.UTC().Format(time.RFC3339)
	st.Latest, st.Error = rec.Latest, rec.Error
	if rec.Tested != nil {
		st.Tested = rec.Tested
	}
	st.Notice = UntestedNotice(st.Tested, runtime.GOOS)
	return st
}

// ProblemOf is the Problem of an automatic update that failed, if any.
func ProblemOf(st control.UpdateStatus) (control.Problem, bool) {
	if !st.AutoUpdate || st.Error == "" {
		return control.Problem{}, false
	}
	return control.Problem{ID: Failed,
		Summary: "an update couldn't be applied: " + st.Error,
		Fix: "the daemon tries again within 6 hours. Try it now with: " + hint.Command("update") +
			", or turn automatic updates off with: " + hint.Command("config", "set", "auto_update", "false")}, true
}
