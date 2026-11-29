//go:build !linux

package builderpool

import (
	"errors"
	"net"
)

// peerCredentials is Linux-only: builds run on builders only from a Linux controller.
func peerCredentials(net.Conn) (int, int, error) {
	return 0, 0, errors.New("socket peer credentials are read only on Linux")
}
