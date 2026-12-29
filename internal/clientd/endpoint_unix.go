//go:build linux || darwin

package clientd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"wanctl/internal/localuser"
)

func (ep *endpoint) locate() error {
	// Use a short, system-owned sticky parent. Long configuration paths routinely
	// exceed sockaddr_un.sun_path, and TMPDIR is caller-controlled.
	base := "/tmp"
	if runtime.GOOS == "darwin" {
		base = "/private/tmp"
	}
	ep.dir = filepath.Join(base, fmt.Sprintf("wanctl-%d-%s", os.Geteuid(), ep.scope[:32]))
	ep.address = filepath.Join(ep.dir, "client.sock")
	return nil
}

func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func tryLock(f *os.File) error {
	err := unix.Flock(int(f.Fd()), unix.LOCK_NB|unix.LOCK_EX)
	if errors.Is(err, unix.EWOULDBLOCK) {
		return ErrAlreadyRunning
	}
	return err
}

func verifyPeer(c *net.UnixConn) error {
	raw, err := c.SyscallConn()
	if err != nil {
		return ErrAuth
	}
	var ok bool
	err = raw.Control(func(fd uintptr) { ok = peerUID(int(fd), os.Geteuid()) })
	if err != nil || !ok {
		return ErrAuth
	}
	return nil
}

func (ep endpoint) socket() (os.FileInfo, error) {
	info, err := os.Lstat(ep.address)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errAbsent
	}
	if err != nil || info.Mode().Type() != os.ModeSocket || !localuser.Private(ep.address, info, 0600) {
		return nil, ErrAuth
	}
	return info, nil
}

func (ep endpoint) dial(ctx context.Context) (connection, error) {
	if _, err := ep.socket(); err != nil {
		return nil, err
	}
	d := net.Dialer{Timeout: time.Second}
	c, err := d.DialContext(ctx, "unix", ep.address)
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
		return nil, errAbsent
	}
	if err != nil {
		return nil, err
	}
	if err := verifyPeer(c.(*net.UnixConn)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

type unixListener struct {
	*net.UnixListener
	ep   endpoint
	info os.FileInfo
}

func (ep endpoint) listen(ctx context.Context) (listener, error) {
	// Called only under daemon.lock. A busy listener, timeout, peer mismatch
	// or replacement never authorizes cleanup. Require an actual refusal.
	info, err := ep.socket()
	if err == nil {
		c, err := ep.dial(ctx)
		if err == nil {
			c.Close()
			return nil, ErrAlreadyRunning
		}
		if !errors.Is(err, errAbsent) {
			return nil, err
		}
		again, err := ep.socket()
		if err != nil || !os.SameFile(info, again) {
			return nil, ErrAuth
		}
		if err := os.Remove(ep.address); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, errAbsent) {
		return nil, err
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: ep.address, Net: "unix"})
	if err != nil {
		return nil, err
	}
	l.SetUnlinkOnClose(false)
	if err := os.Chmod(ep.address, 0600); err != nil {
		l.Close()
		return nil, err
	}
	info, err = ep.socket()
	if err != nil {
		l.Close()
		return nil, err
	}
	return &unixListener{l, ep, info}, nil
}

func (l *unixListener) accept(ctx context.Context) (connection, error) {
	stop := context.AfterFunc(ctx, func() { l.UnixListener.Close() })
	defer stop()
	c, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	if err := verifyPeer(c); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (l *unixListener) Close() error {
	err := l.UnixListener.Close()
	if current, e := l.ep.socket(); e == nil && os.SameFile(current, l.info) {
		os.Remove(l.ep.address)
	}
	return err
}
