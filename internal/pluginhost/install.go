package pluginhost

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"wanctl/internal/localuser"
	"wanctl/internal/release"
)

// A signed, immutable generation contains all three files. Its name commits
// to the raw manifest. A single owner-only pointer is the publication point.
var pluginIDs = []string{"opencu", "remote-desktop", "tunnel"}

type installed struct {
	manifest Manifest
	artifact release.Artifact
	file     *os.File
}

func (h *userHost) List(ctx context.Context) ([]Descriptor, error) {
	if disabled() {
		return nil, ErrPrivilegedHostDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	root, err := localuser.PrivateDir(h.opts.Dir, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var out []Descriptor
	for _, id := range pluginIDs {
		if _, err := root.Lstat(id + ".active"); errors.Is(err, os.ErrNotExist) {
			continue
		}
		entry, err := h.load(root, id)
		if err != nil {
			return nil, err
		}
		err = release.VerifyArtifact(entry.file, io.Discard, entry.artifact)
		entry.file.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, descriptor(entry.manifest))
	}
	return out, nil
}

func (h *userHost) Install(ctx context.Context, b Bundle) (Descriptor, error) {
	if disabled() {
		return Descriptor{}, ErrPrivilegedHostDisabled
	}
	var zero Descriptor
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if b.Artifact == nil || len(b.Manifest) > release.MaxManifestSize || len(b.Signature) != ed25519.SignatureSize {
		return zero, ErrManifest
	}
	raw, sig := bytes.Clone(b.Manifest), bytes.Clone(b.Signature)
	m, a, err := VerifyManifest(raw, sig, h.opts.HostVersion, h.opts.RevokedKeys...)
	if err != nil {
		return zero, err
	}
	root, err := localuser.PrivateDir(h.opts.Dir, true)
	if err != nil {
		return zero, err
	}
	defer root.Close()
	tmp := "install-" + rand.Text()
	if err := root.Mkdir(tmp, 0700); err != nil {
		return zero, err
	}
	defer root.RemoveAll(tmp)
	stage, err := openSubdir(root, tmp)
	if err != nil {
		return zero, err
	}
	if err = stage.WriteFile(manifestName, raw, 0600); err == nil {
		err = stage.WriteFile(signatureName, sig, 0600)
	}
	if err == nil {
		err = copyArtifact(stage, a, b.Artifact)
	}
	stage.Close()
	if err != nil {
		return zero, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if disabled() {
		return zero, ErrPrivilegedHostDisabled
	}
	// Serialize the compare-and-publish operation across local installers.
	lock, err := localuser.TryLock(root, "install.lock")
	if errors.Is(err, localuser.ErrLocked) {
		return zero, ErrBusy
	}
	if err != nil {
		return zero, err
	}
	defer lock.Close()
	active := m.ID + ".active"
	if _, err := root.Lstat(active); err == nil {
		prev, err := h.load(root, m.ID)
		if err != nil {
			return zero, err
		}
		prev.file.Close()
		cmp, err := release.CompareVersions(versionTag(m.Version), versionTag(prev.manifest.Version))
		if err != nil || cmp <= 0 {
			return zero, ErrVersion
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return zero, err
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	slot := m.ID + "-" + digest
	if _, err := root.Lstat(slot); !errors.Is(err, os.ErrNotExist) {
		return zero, localuser.ErrUnsafe
	}
	if err := root.Rename(tmp, slot); err != nil {
		return zero, err
	}
	ptr := "active-" + rand.Text()
	defer root.Remove(ptr)
	f, err := root.OpenFile(ptr, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err == nil {
		_, err = f.WriteString(digest)
		if err == nil {
			err = f.Sync()
		}
		if e := f.Close(); err == nil {
			err = e
		}
	}
	if err == nil {
		err = root.Rename(ptr, active)
	}
	if err != nil {
		root.RemoveAll(slot)
		return zero, err
	}
	for proc, id := range h.running {
		if id == m.ID {
			proc.cancel()
		}
	}
	return descriptor(m), nil
}

// Pin each directory handle and reject links, junctions and hard-linked files.
func openSubdir(root *os.Root, name string) (*os.Root, error) {
	st, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || !localuser.Private(filepath.Join(root.Name(), name), st, 0700) {
		return nil, localuser.ErrUnsafe
	}
	dir, err := root.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	got, err := dir.Stat(".")
	if err != nil || !os.SameFile(st, got) {
		dir.Close()
		return nil, localuser.ErrUnsafe
	}
	return dir, nil
}

func readSmall(root *os.Root, name string, limit int64) ([]byte, error) {
	f, err := localuser.OpenFile(root, name, os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, ErrManifest
	}
	return b, nil
}

func (h *userHost) load(root *os.Root, id string) (installed, error) {
	var zero installed
	if !slices.Contains(pluginIDs, id) {
		return zero, ErrDenied
	}
	digest, err := readSmall(root, id+".active", sha256.Size*2)
	if err != nil {
		return zero, err
	}
	decoded, err := hex.DecodeString(string(digest))
	if err != nil || len(decoded) != sha256.Size {
		return zero, ErrManifest
	}
	dir, err := openSubdir(root, id+"-"+string(digest))
	if err != nil {
		return zero, err
	}
	defer dir.Close()
	raw, err := readSmall(dir, manifestName, release.MaxManifestSize)
	if err != nil {
		return zero, err
	}
	sum := sha256.Sum256(raw)
	if !bytes.Equal(sum[:], decoded) {
		return zero, ErrSignature
	}
	sig, err := readSmall(dir, signatureName, ed25519.SignatureSize)
	if err != nil {
		return zero, err
	}
	m, a, err := VerifyManifest(raw, sig, h.opts.HostVersion, h.opts.RevokedKeys...)
	if err != nil {
		return zero, err
	}
	if m.ID != id {
		return zero, ErrManifest
	}
	f, err := localuser.OpenFile(dir, a.Name, os.O_RDONLY, 0700)
	if err != nil {
		return zero, err
	}
	return installed{m, a, f}, nil
}

func copyArtifact(dir *os.Root, a release.Artifact, src io.Reader) error {
	f, err := dir.OpenFile(a.Name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0700)
	if err != nil {
		return err
	}
	err = release.VerifyArtifact(src, f, a)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}
