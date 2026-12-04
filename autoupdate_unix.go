//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"

	"wanctl/internal/config"
)

// restartAgentForUpdate re-execs self in place so supervisors and PID files keep tracking the same PID.
func restartAgentForUpdate(self string, osArgs []string, lock *config.AgentLock) (bool, error) {
	_ = lock.Close()
	err := syscall.Exec(self, osArgs, os.Environ())
	return false, fmt.Errorf("exec %s: %w", self, err)
}
