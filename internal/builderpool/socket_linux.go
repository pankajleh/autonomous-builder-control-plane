//go:build linux

package builderpool

import (
	"errors"
	"net"
	"syscall"
)

// peerCredentials answers the uid and PID of the process at the socket's other end (SO_PEERCRED).
func peerCredentials(conn net.Conn) (int, int, error) {
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, 0, errors.New("not a Unix socket")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return 0, 0, err
	}
	var credentials *syscall.Ucred
	var credentialsErr error
	if err := raw.Control(func(fd uintptr) {
		credentials, credentialsErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, 0, err
	}
	if credentialsErr != nil {
		return 0, 0, credentialsErr
	}
	return int(credentials.Uid), int(credentials.Pid), nil
}
