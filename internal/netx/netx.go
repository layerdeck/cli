// Package netx holds the one default dialer. Every network client in this
// module takes a DialFunc, and production code passes netx.Dial(). Tests
// replace the default with one that reaches only this machine
// (testenv.Main), so a test that forgets its own fake server fails by name
// instead of reaching a real server.
package netx

import (
	"context"
	"net"
	"sync"
	"time"
)

// DialFunc is net.Dialer.DialContext's shape.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

var (
	mu   sync.RWMutex
	dial DialFunc = (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext
)

// Dial is the current default dialer.
func Dial() DialFunc {
	mu.RLock()
	defer mu.RUnlock()
	return dial
}

// SetDial replaces the default dialer and returns a function that puts the
// old one back.
func SetDial(d DialFunc) (restore func()) {
	mu.Lock()
	old := dial
	dial = d
	mu.Unlock()
	return func() {
		mu.Lock()
		dial = old
		mu.Unlock()
	}
}
