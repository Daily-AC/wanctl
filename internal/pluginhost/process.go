package pluginhost

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"

	"wanctl/internal/localuser"
	"wanctl/internal/release"
)

const maxProcesses = 8

type process struct {
	cmd    *exec.Cmd
	mux    *Mux
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *process) Close() error {
	p.cancel()
	<-p.done
	return nil
}

type pipes struct {
	io.ReadCloser
	io.WriteCloser
	once sync.Once
}

func (p *pipes) Close() error {
	p.once.Do(func() {
		_ = p.WriteCloser.Close()
		_ = p.ReadCloser.Close()
	})
	return nil
}

func (h *userHost) start(ctx context.Context, id, method string) (_ *process, err error) {
	if disabled() {
		return nil, ErrPrivilegedHostDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.running) >= maxProcesses {
		return nil, ErrBusy
	}
	root, err := localuser.PrivateDir(h.opts.Dir, false)
	if err != nil {
		return nil, err
	}
	// Keep the parent directory pinned until this exact launch is reaped.
	defer func() {
		if err != nil {
			root.Close()
		}
	}()
	entry, err := h.load(root, id)
	if err != nil {
		return nil, err
	}
	defer entry.file.Close()
	if method != "" && !entry.manifest.permits(method) {
		return nil, ErrDenied
	}

	// Never execute the mutable installation path. Copy from the pinned file
	// into a fresh, private working directory and verify that exact copy.
	name := "run-" + rand.Text()
	if err := root.Mkdir(name, 0700); err != nil {
		return nil, err
	}
	dir, err := openSubdir(root, name)
	if err != nil {
		root.RemoveAll(name)
		return nil, err
	}
	defer dir.Close()
	if err := copyArtifact(dir, entry.artifact, entry.file); err != nil {
		root.RemoveAll(name)
		return nil, err
	}
	p, err := spawn(ctx, dir, entry)
	if err != nil {
		root.RemoveAll(name)
		return nil, err
	}
	h.running[p] = id
	go func() {
		<-p.mux.done
		p.cancel()
		_ = p.mux.rw.Close()
		_ = p.cmd.Wait()
		_ = root.RemoveAll(name)
		root.Close()
		h.mu.Lock()
		delete(h.running, p)
		h.mu.Unlock()
		close(p.done)
	}()
	return p, nil
}

func spawn(parent context.Context, dir *os.Root, entry installed) (*process, error) {
	a := entry.artifact
	file, err := localuser.OpenFile(dir, a.Name, os.O_RDONLY, 0700)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := release.VerifyArtifact(file, io.Discard, a); err != nil {
		return nil, err
	}
	// Reject interpreter directives even on Unix, where exec supports them.
	var magic [4]byte
	if _, err := file.ReadAt(magic[:], 0); err != nil || !nativeImage(magic) {
		return nil, ErrPlatform
	}
	ctx, cancel := context.WithTimeout(parent, maxGrant)
	path := filepath.Join(dir.Name(), a.Name)
	cmd := exec.CommandContext(ctx, path)
	cmd.Dir = dir.Name()
	cmd.Env = []string{}
	// A nil stderr goes to the null device without spawning a pipe reader.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		cancel()
		return nil, err
	}
	pair := &pipes{ReadCloser: stdout, WriteCloser: stdin}
	if err := startImage(cmd, file); err != nil {
		cancel()
		pair.Close()
		return nil, err
	}
	expected := identity{entry.manifest.ID, entry.manifest.Version, HostAPI}
	mux, err := newMux(ctx, pair, true, expected, nil, Peer{})
	if err != nil {
		cancel()
		pair.Close()
		cmd.Wait()
		return nil, err
	}
	return &process{cmd: cmd, mux: mux, cancel: cancel, done: make(chan struct{})}, nil
}

func nativeImage(magic [4]byte) bool {
	switch runtime.GOOS {
	case "darwin":
		switch string(magic[:]) {
		case "\xcf\xfa\xed\xfe", "\xfe\xed\xfa\xcf", "\xca\xfe\xba\xbe", "\xca\xfe\xba\xbf":
			return true
		}
	case "linux":
		return string(magic[:]) == "\x7fELF"
	case "windows":
		return string(magic[:2]) == "MZ"
	}
	return false
}

func startImage(cmd *exec.Cmd, file *os.File) error {
	pinned, err := file.Stat()
	if err != nil {
		return err
	}
	if _, err := localuser.CanonicalDir(cmd.Dir); err != nil {
		return localuser.ErrUnsafe
	}
	current, err := os.Lstat(cmd.Path)
	if err != nil || !os.SameFile(pinned, current) || !current.Mode().IsRegular() || !localuser.Private(cmd.Path, current, 0700) {
		return localuser.ErrUnsafe
	}
	if disabled() {
		return ErrPrivilegedHostDisabled
	}
	if err := cmd.Start(); err != nil {
		return errors.New("plugin_start_failed")
	}
	return nil
}
