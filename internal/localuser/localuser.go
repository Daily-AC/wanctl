// Package localuser supplies the fail-closed identity and private filesystem
// checks shared by local, unprivileged components. It has no policy overrides.
package localuser

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var ErrUnsafe = errors.New("unsafe local path or identity")

// CanonicalDir refuses links in the path, including intermediate components.
// Translate only the OS-provided Darwin aliases used by os.TempDir.
func CanonicalDir(path string) (string, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || strings.HasPrefix(path, `\\`) {
		return "", ErrUnsafe
	}
	if runtime.GOOS == "darwin" && (path == "/var" || path == "/tmp" || strings.HasPrefix(path, "/var/") || strings.HasPrefix(path, "/tmp/")) {
		path = "/private" + path
	}
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		if !info.IsDir() || !safeComponent(info) {
			return "", ErrUnsafe
		}
		if filepath.Dir(p) == p {
			break
		}
	}
	return path, nil
}

// PrivateDir opens an owner-only directory. Only its final component may be
// created, and an existing, less restrictive directory is never adopted.
func PrivateDir(path string, create bool) (*os.Root, error) {
	parent, err := CanonicalDir(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	name := filepath.Base(path)
	if !filepath.IsLocal(name) || name == "." {
		return nil, ErrUnsafe
	}
	path = filepath.Join(parent, name)
	if create {
		if err := mkdir(path); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !Private(path, info, 0700) {
		return nil, ErrUnsafe
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		root.Close()
		return nil, ErrUnsafe
	}
	return root, nil
}

// OpenFile requires an existing private regular file. Check identity again
// after opening relative to the pinned root and before reading a single byte.
func OpenFile(root *os.Root, name string, flags int, mode os.FileMode) (*os.File, error) {
	if filepath.Base(name) != name || !filepath.IsLocal(name) {
		return nil, ErrUnsafe
	}
	before, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(root.Name(), name)
	if !before.Mode().IsRegular() || !Private(path, before, mode) {
		return nil, ErrUnsafe
	}
	f, err := root.OpenFile(name, flags|nonblock, 0)
	if err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || !os.SameFile(before, after) || !Private(path, after, mode) || !privateHandle(f) {
		f.Close()
		return nil, ErrUnsafe
	}
	return f, nil
}

var ErrLocked = errors.New("local state locked")

// TryLockFile takes an exclusive nonblocking lock on an already open state
// file. The caller owns the file and releases the lock by closing it.
func TryLockFile(f *os.File) error { return tryLock(f) }

// TryLock takes an exclusive nonblocking lock until the returned file closes.
// Never unlink a lock file because another process may already hold its inode.
func TryLock(root *os.Root, name string) (*os.File, error) {
	if filepath.Base(name) != name || !filepath.IsLocal(name) {
		return nil, ErrUnsafe
	}
	f, err := root.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		f, err = OpenFile(root, name, os.O_RDWR, 0600)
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

// Executable resolves only the running image. Do not search PATH or launch
// from a writable or linked directory. On Linux also compare the running inode.
func Executable() (string, error) {
	path, err := os.Executable()
	if err != nil || !filepath.IsAbs(path) {
		return "", ErrUnsafe
	}
	parent, err := CanonicalDir(filepath.Dir(path))
	if err != nil {
		return "", ErrUnsafe
	}
	path = filepath.Join(parent, filepath.Base(path))
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 || !safeComponent(st) {
		return "", ErrUnsafe
	}
	if runtime.GOOS == "linux" {
		self, err := os.Stat("/proc/self/exe")
		if err != nil || !os.SameFile(st, self) {
			return "", ErrUnsafe
		}
	}
	return path, nil
}
