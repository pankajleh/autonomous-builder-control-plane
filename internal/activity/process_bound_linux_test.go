//go:build linux

package activity

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestABoundCommandNeverWaitsOnAPipeItsChildrenHold is the VPS's hang of 2026-11-29: a walled git read whose command had
// ended while something it started still held its stdout, so Wait never returned and Service.Close held ABCP's shutdown.
// A child in the command's group is killed once it has run; one in a session of its own (bwrap's --new-session) is out
// of reach of the group, but Wait still returns within the WaitDelay.
func TestABoundCommandNeverWaitsOnAPipeItsChildrenHold(t *testing.T) {
	for _, c := range []struct {
		name, script string
		groupKilled  bool
	}{
		{"a child in the command's group", `sleep 30 & echo $! > "$PIDFILE"; echo started`, true},
		{"a child in a session of its own", `setsid sleep 30 & echo $! > "$PIDFILE"; echo started`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if _, err := exec.LookPath("setsid"); err != nil {
				t.Skip("no setsid")
			}
			pidFile := filepath.Join(t.TempDir(), "pid")
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "sh", "-c", c.script)
			cmd.Env = append(os.Environ(), "PIDFILE="+pidFile)
			var out bytes.Buffer
			cmd.Stdout = &out
			cleanup := bound(cmd)
			began := time.Now()
			err := cmd.Run()
			took := time.Since(began)
			cleanup()
			if took > 3*time.Second {
				t.Fatalf("Run took %s, want about the WaitDelay", took)
			}
			if !errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("Run = %v, want exec.ErrWaitDelay: the pipe was still held when Wait gave up", err)
			}
			if strings.TrimSpace(out.String()) != "started" {
				t.Fatalf("output %q", out.String())
			}
			raw, readErr := os.ReadFile(pidFile)
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if readErr != nil || convErr != nil {
				t.Fatalf("child pid: %v %v", readErr, convErr)
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			gone := false
			for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
				if syscall.Kill(pid, 0) != nil {
					gone = true
					break
				}
			}
			if gone != c.groupKilled {
				t.Fatalf("child %d gone=%v, want %v", pid, gone, c.groupKilled)
			}
		})
	}
}

// TestABoundCommandIsKilledWholeAtItsDeadline: the command's group, its children included, is killed when its context
// ends, and Wait returns at once after.
func TestABoundCommandIsKilledWholeAtItsDeadline(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", `sleep 30 & echo $! > "$PIDFILE"; wait`)
	cmd.Env = append(os.Environ(), "PIDFILE="+pidFile)
	var out bytes.Buffer
	cmd.Stdout = &out
	cleanup := bound(cmd)
	began := time.Now()
	err := cmd.Run()
	took := time.Since(began)
	cleanup()
	if err == nil || ctx.Err() == nil {
		t.Fatalf("Run = %v with the context %v, want a killed command", err, ctx.Err())
	}
	if took > 2*time.Second {
		t.Fatalf("Run took %s after a 300 ms deadline", took)
	}
	raw, _ := os.ReadFile(pidFile)
	pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil {
		t.Fatalf("child pid %q", raw)
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
	}
	t.Fatalf("child %d outlived its command's deadline", pid)
}
