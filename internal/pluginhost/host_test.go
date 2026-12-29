package pluginhost

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"wanctl/internal/localuser"
)

// The signed test artifact is this very test binary, copied and started
// directly, with no flags, interpreter, PATH or inherited credentials.
func TestMain(m *testing.M) {
	if strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") == "remote-desktop" {
		if len(os.Args) != 1 || os.Getenv("WANCTL_TOKEN") != "" || os.Getenv("PATH") != "" {
			os.Exit(2)
		}
		rw := &pipes{ReadCloser: os.Stdin, WriteCloser: os.Stdout}
		mux, err := newMux(context.Background(), rw, false, identity{"remote-desktop", "1.0.0", HostAPI})
		if err != nil {
			os.Exit(3)
		}
		for {
			req, s, err := mux.Accept(context.Background())
			if err != nil {
				return
			}
			if req.Plugin != "remote-desktop" || req.Method != "view" || req.Resource != "display" {
				os.Exit(4)
			}
			if _, err := io.Copy(s, s); err != nil {
				return
			}
			if s.CloseWrite() != nil {
				return
			}
		}
	}
	os.Exit(m.Run())
}

func userFixture(t *testing.T) (Host, Gate, string) {
	t.Helper()
	if disabled() {
		t.Skip("requires ordinary user")
	}
	root := filepath.Join(t.TempDir(), "plugins")
	gate := NewGate(allowPolicy())
	h := NewHost(Options{Dir: root, Gate: gate, HostVersion: "v1.2.0"})
	return h, gate, root
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("disabled host read package") }

func TestPrivilegedHostIsInert(t *testing.T) {
	t.Setenv("WANCTL_MODE", "bypass")
	t.Setenv("WANCTL_PLUGIN_ENABLE", "1")
	root := filepath.Join(t.TempDir(), "never-created")
	h := NewHost(Options{Dir: root, HostVersion: "v1.2.0", Gate: NewGate(allowPolicy())})
	if !localuser.Ordinary() || disabled() {
		if _, ok := h.(DisabledHost); !ok {
			t.Fatal("privileged process got a plugin host")
		}
	} else {
		if _, ok := h.(*userHost); !ok {
			t.Fatal("ordinary process denied")
		}
		h = DisabledHost{}
	}
	ctx := t.Context()
	if list, err := h.List(ctx); len(list) != 0 || err != ErrPrivilegedHostDisabled {
		t.Fatal("listed privileged plugins")
	}
	if _, err := h.Install(ctx, Bundle{Artifact: panicReader{}}); err != ErrPrivilegedHostDisabled {
		t.Fatal(err)
	}
	if p, err := h.Start(ctx, "tunnel"); p != nil || err != ErrPrivilegedHostDisabled {
		t.Fatal(err)
	}
	if err := h.Open(ctx, VerifiedGrant{}, nil); err != ErrPrivilegedHostDisabled {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("host touched plugin directory")
	}
}

func activePath(t *testing.T, root string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "remote-desktop.active"))
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "remote-desktop-"+string(b))
}

func TestAtomicInstallRecheckAndRollback(t *testing.T) {
	h, _, root := userFixture(t)
	s := signer(t)
	ctx := t.Context()
	if list, err := h.List(ctx); err != nil || len(list) != 0 {
		t.Fatal("unexpected plugins")
	}
	data := []byte("signed artifact")
	m := s.manifest(data)
	good := s.bundle(m, data)
	invalid := s.bundle(m, data)
	invalid.Signature[0] ^= 1
	if _, err := h.Install(ctx, invalid); !errors.Is(err, ErrSignature) {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad signature created directory")
	}
	if _, err := h.Install(ctx, good); err != nil {
		t.Fatal(err)
	}
	first := activePath(t, root)
	if list, err := h.List(ctx); err != nil || len(list) != 1 || list[0].ID != m.ID {
		t.Errorf("list: %v %v", list, err)
	}
	if _, err := h.Install(ctx, s.bundle(m, data)); !errors.Is(err, ErrVersion) {
		t.Fatal("same version reinstalled")
	}
	m.Version = "1.0.1"
	for _, bad := range [][]byte{data[:4], append(bytes.Clone(data), 1), bytes.Repeat([]byte{1}, len(data))} {
		if _, err := h.Install(ctx, s.bundle(m, bad)); err == nil {
			t.Fatal("bad artifact accepted")
		}
		if activePath(t, root) != first {
			t.Fatal("partial install published")
		}
	}
	if _, err := h.Install(ctx, s.bundle(m, data)); err != nil {
		t.Fatal(err)
	}
	if activePath(t, root) == first {
		t.Fatal("update did not publish")
	}
	m.Version = "1.0.0"
	if _, err := h.Install(ctx, s.bundle(m, data)); !errors.Is(err, ErrVersion) {
		t.Fatal("downgrade accepted")
	}
	if _, err := h.Start(ctx, "../other"); !errors.Is(err, ErrDenied) {
		t.Fatal("accepted path")
	}
	if _, err := h.Start(ctx, m.ID); !errors.Is(err, ErrPlatform) {
		t.Fatalf("non-native image: %v", err)
	}
	RevokedKeyIDs = s.id
	if _, err := h.Start(ctx, m.ID); !errors.Is(err, ErrSignature) {
		t.Fatal("started revoked key")
	}
	RevokedKeyIDs = ""
	path := filepath.Join(activePath(t, root), m.Artifacts[0].Name)
	if err := os.WriteFile(path, []byte("tampered"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Start(ctx, m.ID); err == nil || errors.Is(err, ErrPlatform) {
		t.Fatal("did not reverify artifact")
	}
	if _, err := h.List(ctx); err == nil {
		t.Fatal("listed corrupt installation")
	}
}

func TestLinksRefusedThroughoutInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs developer mode")
	}
	for _, name := range []string{"root", "parent", "active", "generation", "manifest", "signature", "binary"} {
		t.Run(name, func(t *testing.T) {
			h, _, root := userFixture(t)
			s := signer(t)
			data := []byte("signed")
			m := s.manifest(data)
			if name == "root" || name == "parent" {
				if err := os.Symlink(t.TempDir(), root); err != nil {
					t.Fatal(err)
				}
				if name == "parent" {
					h = NewHost(Options{Dir: filepath.Join(root, "child"), HostVersion: "1.2.0"})
				}
				if _, err := h.Install(t.Context(), s.bundle(m, data)); err == nil {
					t.Fatal("installed through link")
				}
				return
			}
			if _, err := h.Install(t.Context(), s.bundle(m, data)); err != nil {
				t.Fatal(err)
			}
			generation := activePath(t, root)
			path := map[string]string{
				"active":     filepath.Join(root, m.ID+".active"),
				"generation": generation,
				"manifest":   filepath.Join(generation, manifestName),
				"signature":  filepath.Join(generation, signatureName),
				"binary":     filepath.Join(generation, m.Artifacts[0].Name),
			}[name]
			if err := os.Rename(path, path+".safe"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(path+".safe", path); err != nil {
				t.Fatal(err)
			}
			if _, err := h.Start(t.Context(), m.ID); err == nil || errors.Is(err, ErrPlatform) {
				t.Fatal("started through link")
			}
			if _, err := h.List(t.Context()); err == nil {
				t.Fatal("listed linked artifact")
			}
			m.Version = "1.1.0"
			if _, err := h.Install(t.Context(), s.bundle(m, data)); err == nil {
				t.Fatal("replaced linked installation")
			}
		})
	}
}

func signedChild(t *testing.T) (Host, Gate, string, signingFixture, []byte) {
	t.Helper()
	h, g, dir := userFixture(t)
	s := signer(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	image, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Install(t.Context(), s.bundle(s.manifest(image), image)); err != nil {
		t.Fatal(err)
	}
	return h, g, dir, s, image
}

func TestSignedProcessAndGrantBridge(t *testing.T) {
	t.Setenv("WANCTL_TOKEN", "fixture")
	h, g, dir, _, _ := signedChild(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	p, err := h.Start(ctx, "remote-desktop")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	a, b := muxPair(t)
	caller, remote := openPair(t, ctx, a, b)
	v, err := g.Admit(ctx, peerFixture(t), openRequest())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.Open(ctx, v, remote) }()
	if _, err := caller.Write([]byte("isolated")); err != nil {
		t.Fatal(err)
	}
	if err := caller.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	reply, err := io.ReadAll(caller)
	if err != nil || string(reply) != "isolated" {
		t.Fatalf("child reply %q: %v", reply, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := h.Open(ctx, v, remote); !errors.Is(err, ErrDenied) {
		t.Fatal("grant replayed")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "run-") {
			t.Fatal("private launch directory leaked")
		}
	}
}

func TestRevocationInterruptsLiveChild(t *testing.T) {
	h, g, _, _, _ := signedChild(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	a, b := muxPair(t)
	caller, remote := openPair(t, ctx, a, b)
	v, err := g.Admit(ctx, peerFixture(t), openRequest())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- h.Open(ctx, v, remote) }()
	if _, err := caller.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(caller, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	g.Revoke(v.ID())
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("revoked bridge reported success")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("child ignored revocation")
	}
	if _, err := caller.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Fatalf("revocation did not reset stream: %v", err)
	}
}

func TestUpgradeStopsOldChildAndRejectsWrongIdentity(t *testing.T) {
	h, _, _, s, image := signedChild(t)
	p, err := h.Start(t.Context(), "remote-desktop")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	m := s.manifest(image)
	m.Version = "1.1.0"
	if _, err := h.Install(t.Context(), s.bundle(m, image)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.(*process).done:
	case <-time.After(3 * time.Second):
		t.Fatal("update left old child running")
	}
	if _, err := h.Start(t.Context(), m.ID); err == nil {
		t.Fatal("child negotiated wrong identity")
	}
}

func TestGrantCannotCrossStreams(t *testing.T) {
	host, gate, _ := userFixture(t)
	a, b := muxPair(t)
	caller, remote := openPair(t, t.Context(), a, b)
	r := openRequest()
	r.RequestID = "separate-request"
	v, err := gate.Admit(t.Context(), peerFixture(t), r)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.Open(t.Context(), v, remote); !errors.Is(err, ErrDenied) {
		t.Fatalf("grant applied to another request: %v", err)
	}
	if _, err := caller.Read(make([]byte, 1)); !errors.Is(err, ErrReset) {
		t.Fatal("unbound stream left open")
	}
	if gate.Recheck(t.Context(), v) == nil {
		t.Fatal("grant still reusable")
	}
}

func TestConcurrentInstallerCannotPublish(t *testing.T) {
	h, _, dir := userFixture(t)
	s := signer(t)
	root, err := localuser.PrivateDir(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lock, err := localuser.TryLock(root, "install.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	data := []byte("fixture")
	if _, err := h.Install(t.Context(), s.bundle(s.manifest(data), data)); !errors.Is(err, ErrBusy) {
		t.Fatalf("publish during conflicting installation: %v", err)
	}
	if list, err := h.List(t.Context()); err != nil || len(list) != 0 {
		t.Fatal("unpublished generation became visible")
	}
}
