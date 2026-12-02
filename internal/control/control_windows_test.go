//go:build windows

package control

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/layerdeck/cli/internal/netx"
)

// The named pipe is deferred to phase 2: until the daemon exists the poke
// says there is none, and the hook sends the outbox itself.
func TestOnWindowsThePokeSaysNoDaemonUntilPhase2(t *testing.T) {
	if err := Poke(context.Background(), netx.Dial(), Path(), PokeTimeout); !errors.Is(err, ErrNoDaemon) {
		t.Errorf("Poke = %v, want ErrNoDaemon", err)
	}
	if _, err := Listen(Path(), "run", nil); err == nil || !strings.Contains(err.Error(), "phase 2") {
		t.Errorf("Listen = %v", err)
	}
}
