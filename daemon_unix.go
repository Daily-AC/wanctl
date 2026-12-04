//go:build !windows

package main

import (
	"context"
	"errors"
	"syscall"
)

// processAlive probes pid via signal 0; EPERM still means the process exists under another user.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func canTerminatePID(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) == nil
}

func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

func terminatePID(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}

func exitWithParent(context.CancelFunc) {}
