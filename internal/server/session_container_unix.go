//go:build !windows

package server

import (
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"
)

// sessionContainer holds the shell's process group (Setpgid/Pgid 0). Kill
// signals -pgid at most once, right when the shell is reaped, to avoid PID reuse.
type sessionContainer struct {
	mu     sync.Mutex
	pgid   int
	killed bool
}

func prepareSessionContainer(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setpgid = true
	cmd.SysProcAttr.Pgid = 0
}

func captureSessionContainer(cmd *exec.Cmd) (*sessionContainer, error) {
	if cmd.Process == nil {
		return nil, errors.New("session shell has not started")
	}
	return &sessionContainer{pgid: cmd.Process.Pid}, nil
}

func (c *sessionContainer) Kill() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pgid <= 0 || c.killed {
		return nil
	}
	c.killed = true
	if err := syscall.Kill(-c.pgid, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return fmt.Errorf("kill session process group %d: %w", c.pgid, err)
	}
	return nil
}

func (c *sessionContainer) Close() error { return nil }
