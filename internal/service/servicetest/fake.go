// Package servicetest is a fake service.Runner: it records every command
// and answers each with what a test scripted, so no test runs systemctl,
// launchctl, schtasks or loginctl.
package servicetest

import (
	"context"
	"os/exec"
	"strings"
	"sync"

	"github.com/layerdeck/cli/internal/service"
)

// Result is one scripted answer.
type Result struct {
	Out    string // standard output
	Code   int    // exit code; not 0 gives a *service.ExitError
	Stderr string
}

// Fake is a service.Runner. A command nobody scripted succeeds with no
// output. Every tool is on the computer unless Missing names it.
type Fake struct {
	mu      sync.Mutex
	calls   []string
	answers map[string][]Result
	missing map[string]bool
	onRun   func(cmd string)
}

// New is a Fake with nothing scripted.
func New() *Fake {
	return &Fake{answers: map[string][]Result{}, missing: map[string]bool{}}
}

// On scripts the answers to cmd, its words joined by single spaces. Each
// call takes the next answer; the last one stays.
func (f *Fake) On(cmd string, answers ...Result) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[cmd] = append(f.answers[cmd], answers...)
	return f
}

// Missing makes the tools not found: Has is false, and Run fails as
// exec does for a program that is not on the PATH.
func (f *Fake) Missing(tools ...string) *Fake {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range tools {
		f.missing[t] = true
	}
	return f
}

// OnRun calls fn with each command before it is answered.
func (f *Fake) OnRun(fn func(cmd string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onRun = fn
}

// Calls are the commands run so far, each joined by single spaces.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// Run is the service.Runner method.
func (f *Fake) Run(_ context.Context, argv ...string) (string, error) {
	cmd := strings.Join(argv, " ")
	f.mu.Lock()
	f.calls = append(f.calls, cmd)
	fn := f.onRun
	var r Result
	if queue := f.answers[cmd]; len(queue) > 0 {
		r = queue[0]
		if len(queue) > 1 {
			f.answers[cmd] = queue[1:]
		}
	}
	missing := f.missing[argv[0]]
	f.mu.Unlock()
	if fn != nil {
		fn(cmd)
	}
	if missing {
		return "", &exec.Error{Name: argv[0], Err: exec.ErrNotFound}
	}
	if r.Code != 0 {
		return r.Out, &service.ExitError{Argv: argv, Code: r.Code, Stderr: r.Stderr}
	}
	return r.Out, nil
}

// Has is the service.Runner method.
func (f *Fake) Has(tool string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.missing[tool]
}
