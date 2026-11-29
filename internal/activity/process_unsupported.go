//go:build !linux

package activity

import (
	"os"
	"os/exec"
	"time"
)

// bound gives a command a WaitDelay where process groups are not available (process_linux.go's bound).
func bound(cmd *exec.Cmd) (cleanup func()) {
	cmd.WaitDelay = time.Second
	return func() {}
}

func pinExecutable(*exec.Cmd, *os.File)             {}
func ownsListener(int, int) bool                    { return false }
func startContained(*exec.Cmd, chan struct{}) error { return ErrUnavailable }
