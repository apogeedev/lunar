//go:build !linux && !darwin

package relay

import (
	"errors"
	"net"
)

// peerUID cannot tell a peer's user here, so every peer is refused.
func peerUID(*net.UnixConn) (int, error) {
	return 0, errors.New("peer credentials are not supported on this system")
}

func peerPID(*net.UnixConn) (int, error) {
	return 0, errors.New("peer credentials are not supported on this system")
}

func parentPID(int) (int, error) {
	return 0, errors.New("processes are not supported on this system")
}
