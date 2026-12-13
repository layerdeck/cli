package logx

import (
	"fmt"
	"runtime"
	"runtime/debug"
)

// Recovered turns r, a value recovered from a panic in who, into an error
// that fails who's work. A panic the Go runtime raised keeps its message,
// and its stack goes to the log: its frames name functions, files and
// lines, never a value. Any other value could hold part of a request or of
// a printer's report, so only its type is kept and nothing is logged.
// Call it on the goroutine that panicked, in its deferred recover.
func Recovered(who string, r any) error {
	if re, ok := r.(runtime.Error); ok {
		Errorf("%s panicked: %s\n%s", who, re.Error(), debug.Stack())
		return fmt.Errorf("%s panicked: %s", who, re.Error())
	}
	return fmt.Errorf("%s panicked (%T)", who, r)
}
