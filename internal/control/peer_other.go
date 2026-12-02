//go:build unix && !linux && !darwin

package control

import (
	"errors"
	"net"
)

// peerUID refuses every connection on a system this client does not
// release for: without a peer check the socket would serve anyone.
func peerUID(net.Conn) (int, error) {
	return -1, errors.New("the control socket checks its peer only on Linux and macOS")
}
