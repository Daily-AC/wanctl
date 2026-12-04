package transport

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	mathrand "math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type closeTrackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

func seededID(t *testing.T, fill byte, cn string) *Identity {
	t.Helper()
	id, err := IdentityFromSeed(bytes.Repeat([]byte{fill}, ed25519.SeedSize), cn)
	if err != nil {
		t.Fatalf("IdentityFromSeed: %v", err)
	}
	return id
}

func TestClientHandshakePinnedMatchUpdatesLastSeen(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	serverID := seededID(t, 0x11, "srv-pinned")
	clientID := seededID(t, 0x22, "cli-pinned")

	known, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if err := known.Pin("alice/box", serverID.Fingerprint, false); err != nil {
		t.Fatalf("Pin: %v", err)
	}
	before, ok := known.GetByName("alice/box")
	if !ok {
		t.Fatal("expected pinned entry before handshake")
	}
	// Ensure wall-clock strictly advances so LastSeen update is observable.
	time.Sleep(5 * time.Millisecond)

	a, b := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	srvErr := make(chan error, 1)
	go func() {
		conn, fp, err := ServerHandshake(ctx, a, serverID)
		if conn != nil {
			_, _ = conn.Read(make([]byte, 1))
			conn.Close()
		}
		if err == nil && fp != clientID.Fingerprint {
			err = fmt.Errorf("server saw client fp %q, want %q", fp, clientID.Fingerprint)
		}
		srvErr <- err
	}()

	dr, err := ClientHandshake(ctx, b, "alice/box", clientID, known)
	if err != nil {
		t.Fatalf("ClientHandshake: %v", err)
	}
	dr.Conn.Close()
	if err := <-srvErr; err != nil {
		t.Fatalf("ServerHandshake: %v", err)
	}

	if dr.FirstSeen {
		t.Fatal("expected FirstSeen == false for already-pinned server")
	}
	if dr.PeerFP != serverID.Fingerprint {
		t.Fatalf("PeerFP = %q, want %q", dr.PeerFP, serverID.Fingerprint)
	}
	after, ok := known.GetByName("alice/box")
	if !ok {
		t.Fatal("pinned entry disappeared after handshake")
	}
	if !after.LastSeen.After(before.LastSeen) {
		t.Fatalf("LastSeen not updated: before=%v after=%v", before.LastSeen, after.LastSeen)
	}

	// Verify LastSeen update was persisted to disk as well.
	reloaded, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	persisted, ok := reloaded.GetByName("alice/box")
	if !ok {
		t.Fatal("pinned entry missing after reload")
	}
	if !persisted.LastSeen.After(before.LastSeen) {
		t.Fatalf("persisted LastSeen not updated: before=%v persisted=%v", before.LastSeen, persisted.LastSeen)
	}
}

func TestClientHandshakeRotatedCertReturnsMismatchAndClosesConn(t *testing.T) {
	serverOrig := seededID(t, 0x31, "srv-orig")
	serverRotated := seededID(t, 0x32, "srv-rotated")
	clientID := seededID(t, 0x33, "cli")

	known := NewMemStore()
	if err := known.Pin("prod/db", serverOrig.Fingerprint, false); err != nil {
		t.Fatalf("Pin: %v", err)
	}

	a, b := net.Pipe()
	tracked := &closeTrackingConn{Conn: b}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		conn, _, _ := ServerHandshake(ctx, a, serverRotated)
		if conn != nil {
			// Read until peer closes to confirm client closed the connection cleanly.
			buf := make([]byte, 1)
			_, _ = conn.Read(buf)
			conn.Close()
		}
	}()

	dr, err := ClientHandshake(ctx, tracked, "prod/db", clientID, known)
	if dr != nil {
		dr.Conn.Close()
		t.Fatalf("expected nil DialResult on mismatch, got %+v", dr)
	}
	var mismatch *MismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected *MismatchError, got %T: %v", err, err)
	}
	if mismatch.Name != "prod/db" || mismatch.Stored != serverOrig.Fingerprint || mismatch.Offered != serverRotated.Fingerprint {
		t.Fatalf("unexpected MismatchError fields: %+v", mismatch)
	}
	if !tracked.closed.Load() {
		t.Fatal("ClientHandshake did not close underlying net.Conn on MismatchError")
	}
	select {
	case <-srvDone:
	case <-time.After(2 * time.Second):
		t.Fatal("server goroutine did not observe closed connection")
	}

	// Stored pin must remain untouched.
	got, ok := known.GetByName("prod/db")
	if !ok || got.Fingerprint != serverOrig.Fingerprint {
		t.Fatalf("stored pin mutated after mismatch: ok=%v fp=%q", ok, got.Fingerprint)
	}
}

func TestClientHandshakeEmptyServerNameFallsBackToKnownHas(t *testing.T) {
	serverID := seededID(t, 0x41, "srv-empty-name")
	clientID := seededID(t, 0x42, "cli-empty-name")
	known := NewMemStore()

	runHandshake := func() *DialResult {
		t.Helper()
		a, b := net.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		srvErr := make(chan error, 1)
		go func() {
			conn, _, err := ServerHandshake(ctx, a, serverID)
			if conn != nil {
				_, _ = conn.Read(make([]byte, 1))
				conn.Close()
			}
			srvErr <- err
		}()
		dr, err := ClientHandshake(ctx, b, "", clientID, known)
		if err != nil {
			t.Fatalf("ClientHandshake: %v", err)
		}
		dr.Conn.Close()
		if err := <-srvErr; err != nil {
			t.Fatalf("ServerHandshake: %v", err)
		}
		return dr
	}

	// Unknown fingerprint -> FirstSeen == true and not auto-persisted.
	dr1 := runHandshake()
	dr1.Conn.Close()
	if !dr1.FirstSeen {
		t.Fatal("expected FirstSeen == true when serverName is empty and fp is unknown")
	}
	if dr1.PeerFP != serverID.Fingerprint {
		t.Fatalf("PeerFP = %q, want %q", dr1.PeerFP, serverID.Fingerprint)
	}
	if known.Has(serverID.Fingerprint) {
		t.Fatal("empty serverName handshake auto-persisted unknown fingerprint")
	}

	// Once known under any name, empty serverName falls back to known.Has(fp).
	if err := known.Add(serverID.Fingerprint, "some-other-name"); err != nil {
		t.Fatalf("Add: %v", err)
	}
	before, ok := known.Get(serverID.Fingerprint)
	if !ok {
		t.Fatal("expected fp in store")
	}
	time.Sleep(5 * time.Millisecond)

	dr2 := runHandshake()
	dr2.Conn.Close()
	if dr2.FirstSeen {
		t.Fatal("expected FirstSeen == false when serverName is empty and fp is known")
	}
	after, ok := known.Get(serverID.Fingerprint)
	if !ok || !after.LastSeen.After(before.LastSeen) {
		t.Fatalf("expected LastSeen update on empty-name fallback: before=%v after=%v", before.LastSeen, after.LastSeen)
	}
}

func TestClientHandshakeCanceledContextClosesConn(t *testing.T) {
	clientID := seededID(t, 0x51, "cli-cancel")
	known := NewMemStore()

	t.Run("already canceled", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		tracked := &closeTrackingConn{Conn: b}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		dr, err := ClientHandshake(ctx, tracked, "alice/dev", clientID, known)
		if err == nil || dr != nil {
			if dr != nil {
				dr.Conn.Close()
			}
			t.Fatalf("expected error on canceled ctx, got dr=%v err=%v", dr, err)
		}
		if !tracked.closed.Load() {
			t.Fatal("ClientHandshake did not close net.Conn on canceled ctx")
		}
	})

	t.Run("canceled mid-handshake", func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		tracked := &closeTrackingConn{Conn: b}

		// Peer reads ClientHello and stalls without replying.
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			buf := make([]byte, 4096)
			_, _ = a.Read(buf)
			// Keep draining until client closes.
			for {
				if _, err := a.Read(buf); err != nil {
					return
				}
			}
		}()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		dr, err := ClientHandshake(ctx, tracked, "alice/dev", clientID, known)
		if err == nil || dr != nil {
			if dr != nil {
				dr.Conn.Close()
			}
			t.Fatalf("expected timeout/cancel error, got dr=%v err=%v", dr, err)
		}
		if !tracked.closed.Load() {
			t.Fatal("ClientHandshake did not close net.Conn after mid-handshake cancellation")
		}
		select {
		case <-peerDone:
		case <-time.After(2 * time.Second):
			t.Fatal("peer did not observe closed pipe")
		}
	})
}

func TestServerHandshakeRejectsClientWithoutCert(t *testing.T) {
	serverID := seededID(t, 0x61, "srv-nocert")
	a, b := net.Pipe()
	trackedServer := &closeTrackingConn{Conn: a}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	type srvRes struct {
		conn *tls.Conn
		fp   string
		err  error
	}
	srvCh := make(chan srvRes, 1)
	go func() {
		conn, fp, err := ServerHandshake(ctx, trackedServer, serverID)
		srvCh <- srvRes{conn, fp, err}
	}()

	// Client presents NO certificate (Certificates is nil).
	cli := tls.Client(b, &tls.Config{
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS13,
		ServerName:         "wanctl",
	})
	_ = cli.HandshakeContext(ctx)
	// In TLS 1.3 the client may consider handshake complete before reading the
	// server's certificate_required alert; reading forces alert processing so
	// both sides complete cleanly without blocking on net.Pipe.
	_, _ = cli.Read(make([]byte, 1))
	cli.Close()

	res := <-srvCh
	if res.conn != nil {
		res.conn.Close()
		t.Fatalf("ServerHandshake accepted client with no certificate (fp=%q)", res.fp)
	}
	if res.err == nil {
		t.Fatal("expected error when client presents no certificate")
	}
	if res.fp != "" {
		t.Fatalf("expected empty fp on failure, got %q", res.fp)
	}
	if !trackedServer.closed.Load() {
		t.Fatal("ServerHandshake did not close net.Conn after rejecting cert-less client")
	}
}

func TestServerHandshakeRejectsTLS12Downgrade(t *testing.T) {
	serverID := seededID(t, 0x62, "srv-tls13")
	clientID := seededID(t, 0x63, "cli-tls12")
	a, b := net.Pipe()
	trackedServer := &closeTrackingConn{Conn: a}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	type srvRes struct {
		conn *tls.Conn
		fp   string
		err  error
	}
	srvCh := make(chan srvRes, 1)
	go func() {
		conn, fp, err := ServerHandshake(ctx, trackedServer, serverID)
		srvCh <- srvRes{conn, fp, err}
	}()

	cli := tls.Client(b, &tls.Config{
		Certificates:       []tls.Certificate{clientID.Cert},
		InsecureSkipVerify: true,
		MinVersion:         tls.VersionTLS12,
		MaxVersion:         tls.VersionTLS12,
		ServerName:         "wanctl",
	})
	cliErr := cli.HandshakeContext(ctx)
	cli.Close()

	res := <-srvCh
	if res.conn != nil {
		res.conn.Close()
		t.Fatal("ServerHandshake accepted TLS 1.2 downgrade")
	}
	if res.err == nil {
		t.Fatal("expected ServerHandshake to reject TLS 1.2")
	}
	if cliErr == nil {
		t.Fatal("expected TLS 1.2 client handshake to fail against TLS 1.3-only server")
	}
	if !trackedServer.closed.Load() {
		t.Fatal("ServerHandshake did not close net.Conn on TLS 1.2 rejection")
	}
}

func TestServerHandshakeCanceledContextClosesConn(t *testing.T) {
	serverID := seededID(t, 0x64, "srv-cancel")
	a, b := net.Pipe()
	defer b.Close()
	trackedServer := &closeTrackingConn{Conn: a}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	conn, fp, err := ServerHandshake(ctx, trackedServer, serverID)
	if conn != nil || fp != "" || err == nil {
		if conn != nil {
			conn.Close()
		}
		t.Fatalf("expected error on canceled ctx, got conn=%v fp=%q err=%v", conn, fp, err)
	}
	if !trackedServer.closed.Load() {
		t.Fatal("ServerHandshake did not close net.Conn on canceled ctx")
	}
}

func TestClientHandshakeRejectsTLS12Downgrade(t *testing.T) {
	serverID := seededID(t, 0x65, "srv-tls12")
	clientID := seededID(t, 0x66, "cli-tls13")
	known := NewMemStore()

	a, b := net.Pipe()
	trackedClient := &closeTrackingConn{Conn: b}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		srv := tls.Server(a, &tls.Config{
			Certificates: []tls.Certificate{serverID.Cert},
			ClientAuth:   tls.RequireAnyClientCert,
			MinVersion:   tls.VersionTLS12,
			MaxVersion:   tls.VersionTLS12,
		})
		_ = srv.HandshakeContext(ctx)
		srv.Close()
	}()

	dr, err := ClientHandshake(ctx, trackedClient, "legacy/dev", clientID, known)
	if dr != nil || err == nil {
		if dr != nil {
			dr.Conn.Close()
		}
		t.Fatalf("ClientHandshake accepted TLS 1.2 server: dr=%v err=%v", dr, err)
	}
	if !trackedClient.closed.Load() {
		t.Fatal("ClientHandshake did not close net.Conn on TLS 1.2 downgrade")
	}
	<-srvDone
}

func TestIdentityFromSeedDeterminismValidationAndZeroSeed(t *testing.T) {
	t.Run("determinism across calls", func(t *testing.T) {
		seed := bytes.Repeat([]byte{0xab}, ed25519.SeedSize)
		id1, err := IdentityFromSeed(seed, "ns/alice")
		if err != nil {
			t.Fatalf("first call: %v", err)
		}
		id2, err := IdentityFromSeed(seed, "ns/alice")
		if err != nil {
			t.Fatalf("second call: %v", err)
		}
		if id1.Fingerprint != id2.Fingerprint {
			t.Fatalf("fingerprints differ: %q vs %q", id1.Fingerprint, id2.Fingerprint)
		}
		if !bytes.Equal(id1.Cert.Certificate[0], id2.Cert.Certificate[0]) {
			t.Fatal("DER certificates differ for identical seed and commonName")
		}
		if id1.Leaf.SerialNumber.Cmp(id2.Leaf.SerialNumber) != 0 {
			t.Fatalf("serial numbers differ: %v vs %v", id1.Leaf.SerialNumber, id2.Leaf.SerialNumber)
		}
		if id1.Leaf.Subject.CommonName != "ns/alice" {
			t.Fatalf("CommonName = %q, want ns/alice", id1.Leaf.Subject.CommonName)
		}
		if !ValidFingerprint(id1.Fingerprint) {
			t.Fatalf("generated invalid fingerprint %q", id1.Fingerprint)
		}

		// Different seed produces distinct identity.
		other, err := IdentityFromSeed(bytes.Repeat([]byte{0xac}, ed25519.SeedSize), "ns/alice")
		if err != nil {
			t.Fatalf("other seed: %v", err)
		}
		if other.Fingerprint == id1.Fingerprint {
			t.Fatal("distinct seeds collided on fingerprint")
		}
	})

	t.Run("rejects wrong seed lengths", func(t *testing.T) {
		for _, n := range []int{0, 1, 16, 31, 33, 64} {
			var seed []byte
			if n > 0 {
				seed = make([]byte, n)
			}
			id, err := IdentityFromSeed(seed, "test")
			if err == nil || id != nil {
				t.Errorf("len=%d: expected error and nil identity, got id=%v err=%v", n, id, err)
			}
		}
	})

	t.Run("all-zero seed uses serial 1 fallback", func(t *testing.T) {
		zeroSeed := make([]byte, ed25519.SeedSize)
		id1, err := IdentityFromSeed(zeroSeed, "zero-node")
		if err != nil {
			t.Fatalf("all-zero seed failed: %v", err)
		}
		id2, err := IdentityFromSeed(zeroSeed, "zero-node")
		if err != nil {
			t.Fatalf("all-zero seed second call failed: %v", err)
		}
		if id1.Leaf.SerialNumber.Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("serial = %v, want 1", id1.Leaf.SerialNumber)
		}
		if id1.Fingerprint != id2.Fingerprint {
			t.Fatalf("all-zero seed not deterministic: %q vs %q", id1.Fingerprint, id2.Fingerprint)
		}

		// First 16 bytes zero, last 16 bytes non-zero also triggers serial == 1.
		halfZero := append(make([]byte, 16), bytes.Repeat([]byte{0x07}, 16)...)
		idHalf, err := IdentityFromSeed(halfZero, "half-zero")
		if err != nil {
			t.Fatalf("half-zero seed failed: %v", err)
		}
		if idHalf.Leaf.SerialNumber.Cmp(big.NewInt(1)) != 0 {
			t.Fatalf("half-zero serial = %v, want 1", idHalf.Leaf.SerialNumber)
		}
		if idHalf.Fingerprint == id1.Fingerprint {
			t.Fatal("half-zero seed collided with all-zero seed")
		}
	})
}

func TestLoadOrCreateIdentityFailsClosedOnMissingOrCorruptKey(t *testing.T) {
	t.Run("cert exists but key missing", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)

		orig, err := LoadOrCreateIdentity()
		if err != nil {
			t.Fatalf("initial LoadOrCreateIdentity: %v", err)
		}
		certPath := filepath.Join(dir, "cert.pem")
		keyPath := filepath.Join(dir, "key.pem")
		origCertBytes, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}

		id, err := LoadOrCreateIdentity()
		if err == nil || id != nil {
			t.Fatalf("expected failure when key.pem is missing, got id=%v err=%v", id, err)
		}
		afterCertBytes, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(origCertBytes, afterCertBytes) {
			t.Fatalf("cert.pem was modified on failed load (orig fp=%s)", orig.Fingerprint)
		}
	})

	t.Run("cert exists but key corrupted", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)

		if _, err := LoadOrCreateIdentity(); err != nil {
			t.Fatal(err)
		}
		certPath := filepath.Join(dir, "cert.pem")
		keyPath := filepath.Join(dir, "key.pem")
		origCertBytes, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, []byte("not-a-valid-pem-key\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		id, err := LoadOrCreateIdentity()
		if err == nil || id != nil {
			t.Fatalf("expected failure on corrupted key.pem, got id=%v err=%v", id, err)
		}
		afterCertBytes, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(origCertBytes, afterCertBytes) {
			t.Fatal("cert.pem was overwritten on corrupted key.pem")
		}
	})

	t.Run("cert exists but key belongs to different keypair", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)

		if _, err := LoadOrCreateIdentity(); err != nil {
			t.Fatal(err)
		}
		_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(otherPriv)
		if err != nil {
			t.Fatal(err)
		}
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		if err := os.WriteFile(filepath.Join(dir, "key.pem"), keyPEM, 0o600); err != nil {
			t.Fatal(err)
		}

		id, err := LoadOrCreateIdentity()
		if err == nil || id != nil {
			t.Fatalf("expected failure on mismatched cert/key pair, got id=%v err=%v", id, err)
		}
	})

	t.Run("cert exists but corrupted", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("WANCTL_CONFIG_DIR", dir)

		if _, err := LoadOrCreateIdentity(); err != nil {
			t.Fatal(err)
		}
		certPath := filepath.Join(dir, "cert.pem")
		if err := os.WriteFile(certPath, []byte("corrupt-cert-pem\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		id, err := LoadOrCreateIdentity()
		if err == nil || id != nil {
			t.Fatalf("expected failure on corrupted cert.pem, got id=%v err=%v", id, err)
		}
		after, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != "corrupt-cert-pem\n" {
			t.Fatal("corrupted cert.pem was silently overwritten")
		}
	})
}

func TestStoreGetByNameReloadsAcrossInstances(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())

	store1, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("open store1: %v", err)
	}
	store2, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("open store2: %v", err)
	}

	fp1 := Fingerprint([]byte("server-cert-v1"))
	fp2 := Fingerprint([]byte("server-cert-v2"))

	if _, ok := store1.GetByName("alice/box"); ok {
		t.Fatal("store1 unexpectedly had pin before store2 pinned")
	}
	if err := store2.Pin("alice/box", fp1, false); err != nil {
		t.Fatalf("store2.Pin: %v", err)
	}

	got, ok := store1.GetByName("alice/box")
	if !ok {
		t.Fatal("store1.GetByName did not reload pin written by store2")
	}
	if got.Fingerprint != fp1 {
		t.Fatalf("store1.GetByName fp = %q, want %q", got.Fingerprint, fp1)
	}

	if err := store2.Pin("alice/box", fp2, true); err != nil {
		t.Fatalf("store2.Pin replace: %v", err)
	}
	got, ok = store1.GetByName("alice/box")
	if !ok || got.Fingerprint != fp2 {
		t.Fatalf("store1.GetByName did not reload replaced pin: ok=%v fp=%q want=%q", ok, got.Fingerprint, fp2)
	}

	if err := store2.RemoveName("alice/box"); err != nil {
		t.Fatalf("store2.RemoveName: %v", err)
	}
	if _, ok := store1.GetByName("alice/box"); ok {
		t.Fatal("store1.GetByName still returned pin removed by store2")
	}
}

func TestStoreRemoveNamePreservesSiblingNamesSharingFingerprint(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())

	store, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	fpShared := Fingerprint([]byte("physical-host-cert"))
	fpOther := Fingerprint([]byte("other-host-cert"))

	if err := store.Pin("alice/dev", fpShared, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Pin("bob/dev", fpShared, false); err != nil {
		t.Fatal(err)
	}
	if err := store.Pin("alice/other", fpOther, false); err != nil {
		t.Fatal(err)
	}

	// Removing empty name must be a no-op.
	if err := store.RemoveName(""); err != nil {
		t.Fatalf("RemoveName empty: %v", err)
	}
	if len(store.List()) != 3 {
		t.Fatalf("RemoveName empty altered store: %+v", store.List())
	}

	if err := store.RemoveName("alice/dev"); err != nil {
		t.Fatalf("RemoveName: %v", err)
	}
	if _, ok := store.GetByName("alice/dev"); ok {
		t.Fatal("alice/dev still present after RemoveName")
	}
	if got, ok := store.GetByName("bob/dev"); !ok || got.Fingerprint != fpShared {
		t.Fatalf("sibling bob/dev clobbered: ok=%v got=%+v", ok, got)
	}
	if !store.Has(fpShared) {
		t.Fatal("shared fingerprint disappeared despite sibling pin")
	}
	if got, ok := store.GetByName("alice/other"); !ok || got.Fingerprint != fpOther {
		t.Fatalf("unrelated alice/other clobbered: ok=%v got=%+v", ok, got)
	}

	reopened, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, ok := reopened.GetByName("alice/dev"); ok {
		t.Fatal("removed pin reappeared after reload")
	}
	if got, ok := reopened.GetByName("bob/dev"); !ok || got.Fingerprint != fpShared {
		t.Fatalf("sibling pin missing after reload: ok=%v got=%+v", ok, got)
	}
	if got, ok := reopened.GetByName("alice/other"); !ok || got.Fingerprint != fpOther {
		t.Fatalf("unrelated pin missing after reload: ok=%v got=%+v", ok, got)
	}
}

func TestStoreConcurrentPinRemoveNameTouchNoErrors(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())

	store, err := OpenStore("known_servers.json")
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}

	fps := make([]string, 8)
	for i := range fps {
		fps[i] = Fingerprint([]byte(fmt.Sprintf("concurrent-cert-%d", i)))
	}

	const workers = 12
	const iters = 30
	errCh := make(chan error, workers*iters*3)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			name := fmt.Sprintf("ns/host-%d", worker%4)
			for i := range iters {
				fp := fps[(worker+i)%len(fps)]
				if err := store.Pin(name, fp, true); err != nil {
					errCh <- fmt.Errorf("worker %d iter %d Pin: %w", worker, i, err)
					return
				}
				store.Touch(fp)
				_, _ = store.GetByName(name)
				if i%3 == 0 {
					if err := store.RemoveName(name); err != nil {
						errCh <- fmt.Errorf("worker %d iter %d RemoveName: %w", worker, i, err)
						return
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Errorf("concurrent store operation failed: %v", err)
	}

	// The persisted JSON on disk must remain parseable after concurrency.
	if _, err := OpenStore("known_servers.json"); err != nil {
		t.Fatalf("store file corrupted after concurrent writes: %v", err)
	}
}

func TestValidFingerprintBoundaryMatrix(t *testing.T) {
	// Raw bytes chosen so standard base64 contains both '+' and '/' (0xfb, 0xff).
	rawWithSymbols := bytes.Repeat([]byte{0xfb, 0xff}, 16)
	validStd := "SHA256:" + base64.StdEncoding.EncodeToString(rawWithSymbols)
	validB64 := strings.TrimPrefix(validStd, "SHA256:")
	if !strings.Contains(validB64, "+") || !strings.Contains(validB64, "/") {
		t.Fatalf("test fixture did not produce + and / in base64: %q", validB64)
	}

	validCases := []struct {
		name string
		fp   string
	}{
		{"from Fingerprint non-empty", Fingerprint([]byte("cert-der"))},
		{"from Fingerprint empty", Fingerprint(nil)},
		{"all zero digest", "SHA256:" + base64.StdEncoding.EncodeToString(make([]byte, sha256.Size))},
		{"std alphabet with + and /", validStd},
	}
	for _, tc := range validCases {
		if !ValidFingerprint(tc.fp) {
			t.Errorf("valid case %q (%q) was rejected", tc.name, tc.fp)
		}
	}

	invalidCases := []struct {
		name string
		fp   string
	}{
		{"empty", ""},
		{"prefix only", "SHA256:"},
		{"lowercase prefix", "sha256:" + validB64},
		{"missing prefix", validB64},
		{"31 bytes decoded", "SHA256:" + base64.StdEncoding.EncodeToString(make([]byte, 31))},
		{"33 bytes decoded", "SHA256:" + base64.StdEncoding.EncodeToString(make([]byte, 33))},
		{"unpadded RawStdEncoding", "SHA256:" + base64.RawStdEncoding.EncodeToString(rawWithSymbols)},
		{"URL-safe base64", "SHA256:" + base64.URLEncoding.EncodeToString(rawWithSymbols)},
		{"leading space", " " + validStd},
		{"trailing space", validStd + " "},
		{"trailing newline", validStd + "\n"},
		{"embedded newline", "SHA256:" + validB64[:16] + "\n" + validB64[16:]},
		{"embedded CRLF", "SHA256:" + validB64[:16] + "\r\n" + validB64[16:]},
		{"non-canonical trailing base64 bits", "SHA256:" + strings.Repeat("A", 42) + "B="},
		{"invalid base64 chars", "SHA256:" + strings.Repeat("!", 43) + "="},
		{"null byte suffix", validStd + "\x00"},
	}
	for _, tc := range invalidCases {
		if ValidFingerprint(tc.fp) {
			t.Errorf("invalid case %q (%q) was accepted", tc.name, tc.fp)
		}
	}
}

func FuzzValidFingerprint(f *testing.F) {
	raw := bytes.Repeat([]byte{0xfb, 0xff}, 16)
	valid := "SHA256:" + base64.StdEncoding.EncodeToString(raw)
	f.Add(valid)
	f.Add("")
	f.Add("SHA256:")
	f.Add("sha256:" + strings.TrimPrefix(valid, "SHA256:"))
	f.Add(valid + "\n")
	f.Add("SHA256:" + base64.RawStdEncoding.EncodeToString(raw))
	f.Add("SHA256:" + base64.URLEncoding.EncodeToString(raw))
	f.Add("SHA256:AAAA")

	f.Fuzz(func(t *testing.T, s string) {
		got := ValidFingerprint(s)
		if !got {
			// If rejected, ensure a genuinely canonical SHA256:<std-b64-of-32-bytes> was not rejected.
			if strings.HasPrefix(s, "SHA256:") && !strings.ContainsAny(s, "\r\n") {
				body := strings.TrimPrefix(s, "SHA256:")
				if dec, err := base64.StdEncoding.Strict().DecodeString(body); err == nil && len(dec) == sha256.Size {
					if base64.StdEncoding.EncodeToString(dec) == body {
						t.Fatalf("ValidFingerprint rejected canonical fingerprint %q", s)
					}
				}
			}
			return
		}
		// If accepted, it MUST be a canonical single-line SHA256:<base64(32 bytes)>.
		if !strings.HasPrefix(s, "SHA256:") {
			t.Fatalf("accepted string without SHA256: prefix: %q", s)
		}
		if strings.ContainsAny(s, " \t\r\n") {
			t.Fatalf("accepted fingerprint containing whitespace/newline: %q", s)
		}
		body := strings.TrimPrefix(s, "SHA256:")
		dec, err := base64.StdEncoding.Strict().DecodeString(body)
		if err != nil || len(dec) != sha256.Size {
			t.Fatalf("accepted non-strict or wrong-length base64 %q: err=%v len=%d", s, err, len(dec))
		}
		if canonical := "SHA256:" + base64.StdEncoding.EncodeToString(dec); s != canonical {
			t.Fatalf("accepted non-canonical fingerprint %q (canonical %q)", s, canonical)
		}
	})
}

// TestTOFUStateMachinePBT drives a reference model against Store and real
// TLS 1.3 ClientHandshake/ServerHandshake transitions to verify TOFU never
// silently pins, never silently overwrites a mismatch, and never clobbers
// sibling names.
func TestTOFUStateMachinePBT(t *testing.T) {
	servers := make([]*Identity, 5)
	for i := range servers {
		servers[i] = seededID(t, byte(0x80+i), fmt.Sprintf("pbt-srv-%d", i))
	}
	clientID := seededID(t, 0x99, "pbt-cli")
	names := []string{"alice/box", "alice/laptop", "bob/box", "shared/host"}

	rng := mathrand.New(mathrand.NewPCG(20261205, 42))
	store := NewMemStore()
	oracle := map[string]string{}

	checkInvariants := func(step int, action string) {
		t.Helper()
		for _, n := range names {
			got, ok := store.GetByName(n)
			want, wantOK := oracle[n]
			if ok != wantOK {
				t.Fatalf("step %d (%s): name %q presence=%v want=%v (got=%+v wantFP=%q)", step, action, n, ok, wantOK, got, want)
			}
			if ok && got.Fingerprint != want {
				t.Fatalf("step %d (%s): name %q fp=%q want=%q", step, action, n, got.Fingerprint, want)
			}
		}
		if len(store.List()) != len(oracle) {
			t.Fatalf("step %d (%s): store len=%d want=%d", step, action, len(store.List()), len(oracle))
		}
	}

	const steps = 160
	for step := range steps {
		name := names[rng.IntN(len(names))]
		srv := servers[rng.IntN(len(servers))]
		op := rng.IntN(5)

		switch op {
		case 0, 1: // Real TLS handshake (FirstSeen / Match / Mismatch)
			a, b := net.Pipe()
			tracked := &closeTrackingConn{Conn: b}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)

			srvDone := make(chan error, 1)
			go func() {
				conn, _, err := ServerHandshake(ctx, a, srv)
				if conn != nil {
					_, _ = conn.Read(make([]byte, 1))
					conn.Close()
				}
				srvDone <- err
			}()

			dr, err := ClientHandshake(ctx, tracked, name, clientID, store)
			wantFP, pinned := oracle[name]
			switch {
			case !pinned:
				if err != nil {
					cancel()
					t.Fatalf("step %d handshake(first-seen %s): unexpected err %v", step, name, err)
				}
				if !dr.FirstSeen || dr.PeerFP != srv.Fingerprint {
					dr.Conn.Close()
					cancel()
					t.Fatalf("step %d handshake(first-seen %s): FirstSeen=%v fp=%q want=%q", step, name, dr.FirstSeen, dr.PeerFP, srv.Fingerprint)
				}
				dr.Conn.Close()
			case wantFP == srv.Fingerprint:
				if err != nil {
					cancel()
					t.Fatalf("step %d handshake(match %s): unexpected err %v", step, name, err)
				}
				if dr.FirstSeen || dr.PeerFP != srv.Fingerprint {
					dr.Conn.Close()
					cancel()
					t.Fatalf("step %d handshake(match %s): FirstSeen=%v fp=%q", step, name, dr.FirstSeen, dr.PeerFP)
				}
				dr.Conn.Close()
			default:
				var mismatch *MismatchError
				if !errors.As(err, &mismatch) {
					if dr != nil {
						dr.Conn.Close()
					}
					cancel()
					t.Fatalf("step %d handshake(mismatch %s): want *MismatchError, got %v", step, name, err)
				}
				if mismatch.Stored != wantFP || mismatch.Offered != srv.Fingerprint || mismatch.Name != name {
					cancel()
					t.Fatalf("step %d handshake(mismatch %s): bad fields %+v", step, name, mismatch)
				}
				if !tracked.closed.Load() {
					cancel()
					t.Fatalf("step %d handshake(mismatch %s): conn not closed", step, name)
				}
			}
			<-srvDone
			cancel()
			checkInvariants(step, "handshake")

		case 2: // Pin(replace=false)
			err := store.Pin(name, srv.Fingerprint, false)
			wantFP, pinned := oracle[name]
			if !pinned || wantFP == srv.Fingerprint {
				if err != nil {
					t.Fatalf("step %d Pin(replace=false, %s): unexpected err %v", step, name, err)
				}
				oracle[name] = srv.Fingerprint
			} else {
				var mismatch *MismatchError
				if !errors.As(err, &mismatch) {
					t.Fatalf("step %d Pin(replace=false, %s) on mismatch: want *MismatchError, got %v", step, name, err)
				}
			}
			checkInvariants(step, "pin-noreplace")

		case 3: // Pin(replace=true)
			if err := store.Pin(name, srv.Fingerprint, true); err != nil {
				t.Fatalf("step %d Pin(replace=true, %s): %v", step, name, err)
			}
			oracle[name] = srv.Fingerprint
			checkInvariants(step, "pin-replace")

		case 4: // RemoveName
			if err := store.RemoveName(name); err != nil {
				t.Fatalf("step %d RemoveName(%s): %v", step, name, err)
			}
			delete(oracle, name)
			checkInvariants(step, "remove-name")
		}
	}
}
