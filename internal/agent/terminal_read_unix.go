//go:build !windows

package agent

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// The terminal loop is the only owner reading this descriptor. A terminal
// in canonical mode becomes readable on a complete line; a pipe may instead
// produce a partial line. Keep the caller's descriptor and mode unchanged.
func readTerminal(in *os.File, buf []byte) (int, error) {
	fd := int(in.Fd())
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 0)
	if err == unix.EINTR || err == nil && n == 0 {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if fds[0].Revents&unix.POLLIN == 0 {
		return 0, io.EOF
	}
	n, err = unix.Read(fd, buf)
	if err == unix.EINTR || err == unix.EAGAIN {
		return 0, nil
	}
	if err == nil && n == 0 {
		err = io.EOF
	}
	return n, err
}
