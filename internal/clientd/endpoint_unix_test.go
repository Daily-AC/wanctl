//go:build (darwin || linux) && !android

package clientd

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"wanctl/internal/apppaths"
	"wanctl/internal/localuser"
)

// Exercise the exact detached executable, lock and profile arguments under
// go test. Keep its idle exit short and never dispatch a device operation.
func TestMain(m *testing.M) {
	if len(os.Args) == 5 && os.Args[1] == "--profile" && os.Args[3] == "clientd" && os.Args[4] == "--idle" {
		if apppaths.SetActiveProfile(os.Args[2]) != nil || Serve(context.Background(), time.Second) != nil {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func isolatedEndpoint(t *testing.T) endpoint {
	t.Helper()
	if !localuser.Ordinary() {
		t.Skip("requires a non-elevated user")
	}
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_PROFILE", "default")
	t.Setenv("WANCTL_TOKEN", "")
	ep, err := currentEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(ep.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected preexisting endpoint")
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(ep.dir); err != nil {
			t.Error(err)
		}
	})
	return ep
}

func TestPrivateSocketLockAndStaleRecovery(t *testing.T) {
	ep := isolatedEndpoint(t)
	root, err := localuser.PrivateDir(ep.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	lockFile, err := lock(root, "daemon.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	checkServing := func(l listener) {
		t.Helper()
		if _, err := lock(root, "daemon.lock"); !errors.Is(err, ErrAlreadyRunning) {
			t.Fatalf("second lock: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		c, err := ep.dial(ctx)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		defer c.Close()
		server, err := l.accept(ctx)
		if err != nil {
			t.Fatalf("accept: %v", err)
		}
		server.Close()
	}
	ln, err := ep.listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	for path, mode := range map[string]os.FileMode{ep.dir: 0700, ep.address: 0600} {
		st, err := os.Lstat(path)
		if err != nil || st.Mode().Perm() != mode {
			t.Fatalf("mode %s: %v", path, err)
		}
	}
	checkServing(ln)
	if _, err := ep.listen(t.Context()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatal("live listener replaced")
	}

	// Leave the socket path behind as a crashed daemon would. A rebind can
	// reuse its inode immediately, so check for refusal followed by service.
	if err := ln.(*unixListener).UnixListener.Close(); err != nil {
		t.Fatal(err)
	}
	c, err := net.DialTimeout("unix", ep.address, time.Second)
	if err == nil {
		c.Close()
		t.Fatal("closed listener still reachable")
	}
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("expected connection refused on stale socket, got %v", err)
	}
	fresh, err := ep.listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	checkServing(fresh)
	if _, err := newSecret(root); err != nil {
		t.Fatal(err)
	}
	file, err := root.Lstat(secretName)
	if err != nil || file.Mode().Perm() != 0600 {
		t.Fatal("secret is not private")
	}
}

func TestSymlinksAndOpenModesRefused(t *testing.T) {
	ep := isolatedEndpoint(t)
	if err := os.Symlink(t.TempDir(), ep.dir); err != nil {
		t.Fatal(err)
	}
	if _, err := localuser.PrivateDir(ep.dir, true); err == nil {
		t.Fatal("followed state directory link")
	}
	if err := os.Remove(ep.dir); err != nil {
		t.Fatal(err)
	}
	root, err := localuser.PrivateDir(ep.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	target := filepath.Join(t.TempDir(), "other")
	if err := os.WriteFile(target, make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{ep.address, filepath.Join(ep.dir, secretName), filepath.Join(ep.dir, "start.lock")} {
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ep.listen(t.Context()); err == nil {
		t.Error("accepted socket symlink")
	}
	if _, err := ep.dial(t.Context()); err == nil {
		t.Error("dialed socket symlink")
	}
	if _, err := newSecret(root); err == nil {
		t.Error("replaced secret symlink")
	}
	if _, err := lock(root, "start.lock"); err == nil {
		t.Error("locked symlink")
	}
	if err := os.Chmod(ep.dir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := localuser.PrivateDir(ep.dir, true); err == nil {
		t.Fatal("adopted non-private directory")
	}
}

func TestConcurrentAutoStart(t *testing.T) {
	ep := isolatedEndpoint(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			c, err := (Local{AutoStart: true}).Open(ctx, Start{Op: "ping"})
			if err != nil {
				t.Errorf("open: %v", err)
				return
			}
			ev, err := c.Recv()
			if err != nil || ev.Kind != "result" {
				t.Errorf("ping: %v %+v", err, ev)
			}
		})
	}
	wg.Wait()
	if _, err := ep.socket(); err != nil {
		t.Fatal(err)
	}
	if err := (&server{}).serve(ctx, ep, 0); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatal("second daemon admitted")
	}
	for {
		if _, err := os.Lstat(ep.address); errors.Is(err, os.ErrNotExist) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("auto-started process did not expire")
		case <-time.After(25 * time.Millisecond):
		}
	}
	if _, err := os.Lstat(filepath.Join(ep.dir, secretName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("secret not removed")
	}
}

func TestConfigSnapshots(t *testing.T) {
	ep := isolatedEndpoint(t)
	previous, err := ep.snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, value string
		changed     bool
	}{
		{"token", "fake-credential", true},
		{"known_servers.json", `[{"name":"lab","fingerprint":"a","last_seen":1},{"name":"test","fingerprint":"b"}]`, true},
		{"known_servers.json", `[{"name":"test","fingerprint":"b"},{"name":"lab","fingerprint":"a","last_seen":2}]`, false},
		{"known_servers.json", `[{"name":"lab","fingerprint":"other"}]`, true},
		{"proxy", "none", true},
		{"token", "", true},
	} {
		if err := os.WriteFile(filepath.Join(ep.config, tc.name), []byte(tc.value), 0600); err != nil {
			t.Fatal(err)
		}
		k, err := ep.snapshot()
		if err != nil || (k != previous) != tc.changed {
			t.Fatalf("snapshot %s changed=%t: %v", tc.name, k != previous, err)
		}
		previous = k
	}
	before, err := currentEndpoint()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WANCTL_PROFILE", "another")
	if _, err := apppaths.ConfigDir(); err != nil {
		t.Fatal(err)
	}
	after, err := currentEndpoint()
	if err != nil || before.scope == after.scope || before.address == after.address {
		t.Fatal("profiles not isolated")
	}
}

func TestUnavailableBeforeStart(t *testing.T) {
	ep := isolatedEndpoint(t)
	f := &fallbackCounter{}
	_, _ = (Local{Fallback: f}).Open(t.Context(), Start{Op: "ping"})
	if f.count != 1 {
		t.Fatal("missing endpoint did not use fallback")
	}
	if _, err := os.Lstat(ep.dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("probe created state")
	}
	t.Setenv("WANCTL_TOKEN", "fake-override")
	_, _ = (Local{Fallback: f, AutoStart: true}).Open(t.Context(), Start{Op: "ping"})
	if f.count != 2 {
		t.Fatal("override reached daemon")
	}
}

func TestRejectWrongPeerUID(t *testing.T) {
	ep := isolatedEndpoint(t)
	root, err := localuser.PrivateDir(ep.dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ln, err := ep.listen(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	c, err := ep.dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	raw, err := c.(*net.UnixConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if err := raw.Control(func(fd uintptr) {
		if peerUID(int(fd), os.Geteuid()+1) {
			t.Error("accepted different user")
		}
	}); err != nil {
		t.Fatal(err)
	}
}
