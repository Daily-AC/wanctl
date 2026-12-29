// Package clientd runs a local controller for one login and one pinned
// configuration profile. No operation accepts credentials or a local path.
package clientd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/localuser"
)

var (
	ErrUnavailable    = errors.New("clientd_unavailable")
	ErrAuth           = errors.New("clientd_auth_failed")
	ErrAlreadyRunning = errors.New("clientd_already_running")
	errAbsent         = errors.New("clientd_endpoint_absent")
)

const secretName = "secret"

type endpoint struct {
	profile, config, scope, dir, address string
}

type connection interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

type listener interface {
	accept(context.Context) (connection, error)
	Close() error
}

func currentEndpoint() (endpoint, error) {
	if !localuser.Ordinary() {
		return endpoint{}, ErrUnavailable
	}
	name, _, err := apppaths.ActiveProfile()
	if err != nil {
		return endpoint{}, err
	}
	dir, err := apppaths.ProfileDir(name)
	if err != nil {
		return endpoint{}, err
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return endpoint{}, err
	}
	dir, err = localuser.CanonicalDir(dir)
	if err != nil {
		return endpoint{}, err
	}
	digest := sha256.Sum256([]byte(dir + "\x00" + name))
	ep := endpoint{profile: name, config: dir, scope: hex.EncodeToString(digest[:])}
	err = ep.locate()
	return ep, err
}

// The lifetime lock is independent of the short-lived launcher lock. Never
// unlink a lock file because another process may already hold its inode.
func lock(root *os.Root, name string) (*os.File, error) {
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		f, err = localuser.OpenFile(root, name, os.O_RDWR, 0600)
	}
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func readSecret(root *os.Root) ([]byte, error) {
	f, err := localuser.OpenFile(root, secretName, os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil || len(b) != 32 {
		return nil, ErrAuth
	}
	return b, nil
}

func newSecret(root *os.Root) ([]byte, error) {
	if _, err := readSecret(root); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, ErrAuth
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	tmp := "secret-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	defer root.Remove(tmp)
	_, err = f.Write(secret)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if err := root.Rename(tmp, secretName); err != nil {
		return nil, err
	}
	return secret, nil
}

func (ep endpoint) connect(ctx context.Context, auto bool) (connection, error) {
	root, err := localuser.PrivateDir(ep.dir, auto)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrUnavailable
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	c, err := ep.dial(ctx)
	if errors.Is(err, errAbsent) && auto {
		c, err = ep.start(ctx, root)
	}
	if errors.Is(err, errAbsent) {
		return nil, ErrUnavailable
	}
	return c, err
}

func (ep endpoint) secret() ([]byte, error) {
	root, err := localuser.PrivateDir(ep.dir, false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return readSecret(root)
}

func (ep endpoint) start(ctx context.Context, root *os.Root) (connection, error) {
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var startLock *os.File
	defer func() {
		if startLock != nil {
			startLock.Close()
		}
	}()
	for {
		if err := wait.Err(); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, ErrUnavailable
		}
		if startLock == nil {
			var err error
			startLock, err = lock(root, "start.lock")
			if err != nil && !errors.Is(err, ErrAlreadyRunning) {
				return nil, err
			}
			if err == nil {
				if c, err := ep.dial(wait); !errors.Is(err, errAbsent) {
					return c, err
				}
				// Do not launch into a substituted or malformed state directory.
				if _, err := readSecret(root); err != nil && !errors.Is(err, os.ErrNotExist) {
					return nil, ErrAuth
				}
				// Validate the lifetime lock too. A daemon between locking
				// and binding is already starting and should be awaited.
				lifetime, err := lock(root, "daemon.lock")
				if errors.Is(err, ErrAlreadyRunning) {
					continue
				}
				if err != nil {
					return nil, err
				}
				lifetime.Close()
				if err := ep.launch(); err != nil {
					return nil, err
				}
			}
		}
		select {
		case <-wait.Done():
			continue
		case <-time.After(25 * time.Millisecond):
			if c, err := ep.dial(wait); !errors.Is(err, errAbsent) {
				return c, err
			}
		}
	}
}

func (ep endpoint) launch() error {
	exe, err := os.Executable()
	if err != nil || !filepath.IsAbs(exe) {
		return ErrUnavailable
	}
	st, err := os.Lstat(exe)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return ErrAuth
	}
	cmd := exec.Command(exe, "--profile", ep.profile, "clientd", "--idle")
	detach(cmd)
	// Pin the same root even when the parent's override was relative.
	base, err := apppaths.BaseDir()
	if err != nil {
		return err
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return err
	}
	cmd.Env = []string{"WANCTL_CONFIG_DIR=" + base}
	for _, key := range append([]string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "SystemRoot", "TMP", "TEMP", "TMPDIR", "XDG_CONFIG_HOME"}, envKeys...) {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	if err := cmd.Start(); err != nil {
		return ErrUnavailable
	}
	go cmd.Wait()
	return nil
}
