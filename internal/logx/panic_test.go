package logx

import (
	"strings"
	"testing"
)

func at(xs []int, i int) int { return xs[i] }

func recovered(f func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = Recovered("the sender", r)
		}
	}()
	f()
	return nil
}

func TestARuntimePanicKeepsItsMessageAndLogsItsStack(t *testing.T) {
	var log strings.Builder
	t.Cleanup(SetOutput(&log))
	err := recovered(func() { _ = at(nil, 3) })
	if err == nil || !strings.HasPrefix(err.Error(), "the sender panicked: runtime error: index out of range") {
		t.Errorf("err = %v", err)
	}
	if out := log.String(); !strings.Contains(out, "the sender panicked: runtime error") || !strings.Contains(out, "logx.at") {
		t.Errorf("the log lacks the message or the stack:\n%s", out)
	}
}

func TestAnOtherPanicKeepsOnlyItsType(t *testing.T) {
	var log strings.Builder
	t.Cleanup(SetOutput(&log))
	err := recovered(func() { panic("code-SECRET") })
	if err == nil || err.Error() != "the sender panicked (string)" {
		t.Errorf("err = %v", err)
	}
	if log.Len() != 0 {
		t.Errorf("the log holds %q", log.String())
	}
}
