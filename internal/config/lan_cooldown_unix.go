//go:build !windows

package config

import (
	"os"
	"syscall"
)

// Do not follow a swapped symlink or block on a FIFO before checking the fd.
const cooldownOpenFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK

func protectCooldownFile(f *os.File, info os.FileInfo) error {
	// Tightening permissions on a hard link would also change another file.
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Nlink != 1 {
		return errUnsafeCooldownFile
	}
	if info.Mode().Perm() != 0o600 {
		return f.Chmod(0o600)
	}
	return nil
}
