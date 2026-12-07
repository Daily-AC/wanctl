//go:build windows

package main

import (
	"fmt"
	"os"

	"wanctl/internal/apppaths"
	"wanctl/internal/config"
)

// restartAgentForUpdate lets a supervisor respawn the new binary, or detaches a
// replacement directly when unmanaged (returning true if the successor owns PID files).
func restartAgentForUpdate(self string, osArgs []string, lock *config.AgentLock) (bool, error) {
	if config.ManagedPID() == os.Getpid() {
		return false, nil
	}
	logf, _, err := openAgentLog()
	if err != nil {
		return false, err
	}
	defer logf.Close()

	// Release lock and PID file before spawning so the successor can acquire them.
	_ = lock.Close()
	_ = config.RemovePID()

	cmd := selfCommand(self, append([]string{"agent"}, successorArgs(osArgs)...)...)
	if prof, _, perr := apppaths.ActiveProfile(); perr == nil && prof != "" {
		cmd.Env = withEnvVar(os.Environ(), apppaths.EnvProfile, prof)
	}
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.SysProcAttr = detachSysProcAttr()
	if err := cmd.Start(); err != nil {
		return false, fmt.Errorf("start updated agent: %w", err)
	}
	pid := cmd.Process.Pid // capture before Release() zeroes it
	_ = config.WritePID(pid)
	_ = cmd.Process.Release()
	return true, nil
}
