package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wanctl/internal/agent"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/transport"
	"wanctl/internal/wsconn"
)

type relayCounters struct {
	dials    atomic.Int64
	resolves atomic.Int64
	peers    atomic.Int64

	mu       sync.Mutex
	dropNext bool
	dropped  map[string]bool
	lastSID  string
}

func (rc *relayCounters) dropLastSession() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.dropped == nil {
		rc.dropped = map[string]bool{}
	}
	if rc.lastSID != "" {
		rc.dropped[rc.lastSID] = true
	} else {
		rc.dropNext = true
	}
}

func (rc *relayCounters) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dial", "/h/dial":
			rc.dials.Add(1)
		case "/resolve":
			rc.resolves.Add(1)
		case "/peers", "/h/peers":
			rc.peers.Add(1)
		case "/h/up", "/h/down":
			sid := r.URL.Query().Get("session")
			rc.mu.Lock()
			if sid != "" {
				rc.lastSID = sid
			}
			if rc.dropNext && r.URL.Path == "/h/up" && sid != "" {
				rc.dropNext = false
				if rc.dropped == nil {
					rc.dropped = map[string]bool{}
				}
				rc.dropped[sid] = true
			}
			gone := rc.dropped[sid]
			rc.mu.Unlock()
			if gone {
				http.Error(w, "session closed", http.StatusGone)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (rc *relayCounters) reset() {
	rc.dials.Store(0)
	rc.resolves.Store(0)
	rc.peers.Store(0)
}

func startPoolFixture(tb testing.TB, transportName string) (baseURL string, ag *agent.Agent, deviceFP string, counters *relayCounters, srv *httptest.Server) {
	tb.Helper()
	counters = &relayCounters{}
	r := relay.New(relay.EnvTokenStore("tok-alice:alice,tok-alice-2:alice,tok-bob:bob"))
	srv = httptest.NewServer(counters.wrap(r.Handler()))
	tb.Cleanup(srv.Close)

	baseURL = srv.URL
	if transportName == "ws" {
		baseURL = "ws" + strings.TrimPrefix(srv.URL, "http")
	}

	tb.Setenv("WANCTL_CONFIG_DIR", tb.TempDir())
	var err error
	ag, err = agent.New(agent.Options{
		RelayURL:  baseURL,
		Token:     "tok-alice",
		Name:      "home-pc",
		AutoYes:   true,
		Mode:      policy.ModeBypass,
		Transport: transportName,
		Version:   "v9.9.9-pool",
	})
	if err != nil {
		tb.Fatal(err)
	}
	devID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		tb.Fatal(err)
	}
	deviceFP = devID.Fingerprint

	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(func() {
		cancel()
		ag.Close()
	})
	go ag.Run(ctx)

	probeID := seededTestID(tb, "probe")
	probe := NewWith(probeID, transport.NewMemStore(), baseURL, "tok-alice", transportName)
	deadline := time.Now().Add(5 * time.Second)
	for {
		devs, err := probe.Peers(ctx)
		if err == nil && len(devs) == 1 {
			break
		}
		if time.Now().After(deadline) {
			tb.Fatalf("agent did not register over %s: %v", transportName, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	counters.reset()
	return baseURL, ag, deviceFP, counters, srv
}

func seededTestID(tb testing.TB, seed string) *transport.Identity {
	tb.Helper()
	raw := make([]byte, 32)
	copy(raw, seed)
	id, err := transport.IdentityFromSeed(raw, "test:"+seed)
	if err != nil {
		tb.Fatal(err)
	}
	return id
}

func makePinnedClient(tb testing.TB, baseURL, token, tr, seed, canonical, deviceFP string) *Client {
	tb.Helper()
	known := transport.NewMemStore()
	if canonical != "" && deviceFP != "" {
		if err := known.Pin(canonical, deviceFP, false); err != nil {
			tb.Fatal(err)
		}
	}
	c := NewWith(seededTestID(tb, seed), known, baseURL, token, tr)
	c.SetLabel("pool-test")
	return c
}

func makeTLSPair(tb testing.TB, serverName string) (clientConn, serverConn *tls.Conn) {
	tb.Helper()
	a, b := net.Pipe()
	serverID := seededTestID(tb, "srv-"+serverName)
	clientID := seededTestID(tb, "cli-"+serverName)
	known := transport.NewMemStore()
	if err := known.Pin(serverName, serverID.Fingerprint, false); err != nil {
		tb.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srvCh := make(chan *tls.Conn, 1)
	errCh := make(chan error, 1)
	go func() {
		sc, _, err := transport.ServerHandshake(ctx, a, serverID)
		if err != nil {
			errCh <- err
			return
		}
		srvCh <- sc
	}()
	dr, err := transport.ClientHandshake(ctx, b, serverName, clientID, known)
	if err != nil {
		a.Close()
		b.Close()
		tb.Fatalf("client handshake: %v", err)
	}
	select {
	case sc := <-srvCh:
		return dr.Conn, sc
	case err := <-errCh:
		dr.Conn.Close()
		tb.Fatalf("server handshake: %v", err)
	}
	return nil, nil
}

func TestSessionPoolReusesConnectionAndSkipsResolve(t *testing.T) {
	for _, tr := range []string{"ws", "http"} {
		t.Run(tr, func(t *testing.T) {
			base, ag, devFP, counters, _ := startPoolFixture(t, tr)
			canonical := "alice/" + ag.DeviceID()
			now := time.Now()
			var clockMu sync.Mutex
			pool := NewSessionPoolWith(PoolOptions{
				IdleTTL:       30 * time.Second,
				MaxIdlePerKey: 2,
				MaxTotalIdle:  8,
				PeerCacheTTL:  5 * time.Second,
			})
			pool.clock = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return now
			}
			defer pool.Close()

			c := makePinnedClient(t, base, "tok-alice", tr, "ctrl-1", canonical, devFP)
			c.UseSessionPool(pool)
			ctx := context.Background()

			// 1. Status (cold dial + resolve)
			st, err := c.Status(ctx, "home-pc")
			if err != nil || st.Version != "v9.9.9-pool" {
				t.Fatalf("status: %+v %v", st, err)
			}
			if got := counters.dials.Load(); got != 1 {
				t.Fatalf("after first status: dials=%d, want 1", got)
			}
			if got := counters.resolves.Load(); got != 1 {
				t.Fatalf("after first status: resolves=%d, want 1", got)
			}

			// Second Client instance with identical credentials/pin shares pool (MCP pattern).
			c2 := makePinnedClient(t, base, "tok-alice", tr, "ctrl-1", canonical, devFP)
			c2.UseSessionPool(pool)

			// 2 & 3. Two consecutive ExecOut (exercises watchPeer pending handoff)
			for i := range 2 {
				var out, errBuf bytes.Buffer
				res, err := c2.ExecOut(ctx, ExecRequest{Target: "home-pc", Command: fmt.Sprintf("echo run-%d", i), OneShot: true}, &out, &errBuf)
				if err != nil || res.Code != 0 || !strings.Contains(out.String(), fmt.Sprintf("run-%d", i)) {
					t.Fatalf("exec %d: res=%+v err=%v out=%q stderr=%q", i, res, err, out.String(), errBuf.String())
				}
			}

			// 4, 5, 6. WriteFile, EditFile, ReadFile using canonical spelling (also cached!)
			filePath := filepath.Join(t.TempDir(), "hello.txt")
			if _, err := c.WriteFile(ctx, WriteRequest{Target: canonical, Path: filePath, Content: "hello world\n"}); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := c2.EditFile(ctx, EditRequest{Target: canonical, Path: filePath, Old: "world", New: "pool"}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			rr, err := c.ReadFile(ctx, ReadRequest{Target: "home-pc", Path: filePath})
			if err != nil || rr.Content != "hello pool\n" {
				t.Fatalf("read: %+v %v", rr, err)
			}

			// 7 & 8. PushBytes + PullBytes
			blobPath := filepath.Join(t.TempDir(), "blob.bin")
			if err := c.PushBytes(ctx, canonical, blobPath, []byte("binary-payload"), 0o644); err != nil {
				t.Fatalf("push bytes: %v", err)
			}
			gotBlob, err := c2.PullBytes(ctx, canonical, blobPath, 1024)
			if err != nil || string(gotBlob) != "binary-payload" {
				t.Fatalf("pull bytes: %q %v", gotBlob, err)
			}

			// 9. LogsTo
			var logsBuf bytes.Buffer
			if err := c.LogsTo(ctx, canonical, "", "", "", 5, &logsBuf); err != nil {
				t.Fatalf("logs: %v", err)
			}

			// 10 & 11. ExecAsync + ExecPollTo
			jobID, err := c.ExecAsync(ctx, canonical, "echo async-ok", "")
			if err != nil || jobID == "" {
				t.Fatalf("exec async: %q %v", jobID, err)
			}
			var pollOut bytes.Buffer
			if _, _, _, err := c2.ExecPollTo(ctx, canonical, jobID, 0, &pollOut); err != nil {
				t.Fatalf("exec poll: %v", err)
			}

			if got := counters.dials.Load(); got != 1 {
				t.Fatalf("11 sequential RPCs over %s performed %d dials, want 1", tr, got)
			}
			if got := counters.resolves.Load(); got != 1 {
				t.Fatalf("11 sequential RPCs over %s performed %d resolves, want 1", tr, got)
			}
			if got := pool.idleCount(); got != 1 {
				t.Fatalf("idleCount = %d, want 1", got)
			}

			// Advance past PeerCacheTTL (5s) while still inside IdleTTL (30s):
			// /resolve refreshes once, and the warm mTLS connection is STILL reused!
			clockMu.Lock()
			now = now.Add(6 * time.Second)
			clockMu.Unlock()
			if _, err := c.Status(ctx, "home-pc"); err != nil {
				t.Fatalf("status after peer cache expiry: %v", err)
			}
			if got := counters.resolves.Load(); got != 2 {
				t.Fatalf("after PeerCacheTTL expiry: resolves=%d, want 2", got)
			}
			if got := counters.dials.Load(); got != 1 {
				t.Fatalf("after PeerCacheTTL expiry: dials=%d, want 1 (warm conn should still be reused)", got)
			}
		})
	}
}

func TestSessionPoolStaleConnFallback(t *testing.T) {
	t.Run("ws_single_rpc_server_fallback", func(t *testing.T) {
		devID := seededTestID(t, "single-rpc-dev")
		var dials atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resolve" {
				_ = json.NewEncoder(w).Encode(map[string]string{"target": "alice/single"})
				return
			}
			if r.URL.Path != "/dial" {
				http.NotFound(w, r)
				return
			}
			dials.Add(1)
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			nc := wsconn.FromAccepted(r.Context(), ws)
			defer nc.Close()
			conn, _, err := transport.ServerHandshake(r.Context(), nc, devID)
			if err != nil {
				return
			}
			defer conn.Close()
			if _, err := protocol.ReadMessage(conn); err != nil {
				return
			}
			if err := protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK}); err != nil {
				return
			}
			req, err := protocol.ReadMessage(conn)
			if err != nil {
				return
			}
			switch req.Kind {
			case protocol.KindStatus:
				_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindStatus, Name: "single", Version: "v0.1", ConsoleMode: "bypass"})
			case protocol.KindFileRead:
				_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileResult, File: &protocol.FileResult{Content: "ok\n", TotalLines: 1, FirstLine: 1, LastLine: 1, SizeBytes: 3, SHA256: "abc"}})
			case protocol.KindLogs:
				_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindExit, Code: 0})
			}
			// Simulate an old single-RPC agent that immediately closes after 1 reply.
		}))
		defer srv.Close()

		base := "ws" + strings.TrimPrefix(srv.URL, "http")
		c := makePinnedClient(t, base, "tok", "ws", "ctrl", "alice/single", devID.Fingerprint)
		pool := NewSessionPool()
		defer pool.Close()
		c.UseSessionPool(pool)

		ctx := context.Background()
		if _, err := c.Status(ctx, "alice/single"); err != nil {
			t.Fatalf("status 1: %v", err)
		}
		if _, err := c.Status(ctx, "alice/single"); err != nil {
			t.Fatalf("status 2 after single-RPC close: %v", err)
		}
		if res, err := c.ReadFile(ctx, ReadRequest{Target: "alice/single", Path: "/x"}); err != nil || res.Content != "ok\n" {
			t.Fatalf("read after single-RPC close: %+v %v", res, err)
		}
		if err := c.LogsTo(ctx, "alice/single", "", "", "", 1, io.Discard); err != nil {
			t.Fatalf("logs after single-RPC close: %v", err)
		}
		if got := dials.Load(); got != 4 {
			t.Fatalf("dials = %d, want 4", got)
		}
	})

	t.Run("ws_idle_watcher_evicts_closed_conn_before_mutation", func(t *testing.T) {
		devID := seededTestID(t, "idle-evict-dev")
		var dials atomic.Int64
		var writesOnFirst atomic.Int64
		closeFirst := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resolve" {
				_ = json.NewEncoder(w).Encode(map[string]string{"target": "alice/dev"})
				return
			}
			if r.URL.Path != "/dial" {
				http.NotFound(w, r)
				return
			}
			n := dials.Add(1)
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			nc := wsconn.FromAccepted(r.Context(), ws)
			defer nc.Close()
			conn, _, err := transport.ServerHandshake(r.Context(), nc, devID)
			if err != nil {
				return
			}
			defer conn.Close()
			if _, err := protocol.ReadMessage(conn); err != nil {
				return
			}
			_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK})
			for {
				req, err := protocol.ReadMessage(conn)
				if err != nil {
					return
				}
				switch req.Kind {
				case protocol.KindStatus:
					_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindStatus, Name: "dev", Version: "v1", ConsoleMode: "bypass"})
					if n == 1 {
						<-closeFirst
						return
					}
				case protocol.KindFileWrite:
					if n == 1 {
						writesOnFirst.Add(1)
					}
					_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindFileResult, File: &protocol.FileResult{Created: true, SizeBytes: 2, SHA256: "xx"}})
				}
			}
		}))
		defer srv.Close()

		base := "ws" + strings.TrimPrefix(srv.URL, "http")
		c := makePinnedClient(t, base, "tok", "ws", "ctrl", "alice/dev", devID.Fingerprint)
		pool := NewSessionPool()
		defer pool.Close()
		c.UseSessionPool(pool)

		if _, err := c.Status(context.Background(), "alice/dev"); err != nil {
			t.Fatalf("status: %v", err)
		}
		if pool.idleCount() != 1 {
			t.Fatalf("idleCount = %d, want 1", pool.idleCount())
		}
		// Close server side while idle; idleReader must proactively evict.
		close(closeFirst)
		deadline := time.Now().Add(2 * time.Second)
		for pool.idleCount() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("idleReader did not evict peer-closed conn; idleCount=%d", pool.idleCount())
			}
			time.Sleep(5 * time.Millisecond)
		}
		if _, err := c.WriteFile(context.Background(), WriteRequest{Target: "alice/dev", Path: "/a", Content: "hi"}); err != nil {
			t.Fatalf("write after proactive eviction: %v", err)
		}
		if writesOnFirst.Load() != 0 {
			t.Fatalf("write was sent to closed conn")
		}
		if dials.Load() != 2 {
			t.Fatalf("dials = %d, want 2", dials.Load())
		}
	})

	t.Run("ws_mutation_never_replays_ambiguous_eof", func(t *testing.T) {
		devID := seededTestID(t, "no-replay-dev")
		var dials, writesSeen atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/resolve" {
				_ = json.NewEncoder(w).Encode(map[string]string{"target": "alice/dev"})
				return
			}
			if r.URL.Path != "/dial" {
				http.NotFound(w, r)
				return
			}
			dials.Add(1)
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			nc := wsconn.FromAccepted(r.Context(), ws)
			defer nc.Close()
			conn, _, err := transport.ServerHandshake(r.Context(), nc, devID)
			if err != nil {
				return
			}
			defer conn.Close()
			if _, err := protocol.ReadMessage(conn); err != nil {
				return
			}
			_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindOK})
			for {
				req, err := protocol.ReadMessage(conn)
				if err != nil {
					return
				}
				if req.Kind == protocol.KindStatus {
					_ = protocol.WriteMessage(conn, protocol.Message{Kind: protocol.KindStatus, Name: "dev", Version: "v1", ConsoleMode: "bypass"})
					continue
				}
				if req.Kind == protocol.KindFileWrite {
					writesSeen.Add(1)
					// Drop after receiving mutation without replying -> ambiguous outcome.
					return
				}
			}
		}))
		defer srv.Close()

		base := "ws" + strings.TrimPrefix(srv.URL, "http")
		c := makePinnedClient(t, base, "tok", "ws", "ctrl", "alice/dev", devID.Fingerprint)
		pool := NewSessionPool()
		defer pool.Close()
		c.UseSessionPool(pool)

		if _, err := c.Status(context.Background(), "alice/dev"); err != nil {
			t.Fatalf("status: %v", err)
		}
		_, err := c.WriteFile(context.Background(), WriteRequest{Target: "alice/dev", Path: "/a", Content: "hi"})
		var lost *ResultLostError
		if !errors.As(err, &lost) {
			t.Fatalf("ambiguous write err = %v, want *ResultLostError", err)
		}
		if writesSeen.Load() != 1 || dials.Load() != 1 {
			t.Fatalf("mutation was replayed: writesSeen=%d dials=%d, want 1/1", writesSeen.Load(), dials.Load())
		}
	})

	t.Run("http_closed_session_retries_on_410", func(t *testing.T) {
		base, ag, devFP, counters, _ := startPoolFixture(t, "http")
		canonical := "alice/" + ag.DeviceID()
		pool := NewSessionPool()
		defer pool.Close()
		c := makePinnedClient(t, base, "tok-alice", "http", "ctrl-http", canonical, devFP)
		c.UseSessionPool(pool)

		ctx := context.Background()
		if _, err := c.Status(ctx, canonical); err != nil {
			t.Fatalf("initial status: %v", err)
		}
		if counters.dials.Load() != 1 {
			t.Fatalf("dials = %d, want 1", counters.dials.Load())
		}

		// Simulate a real relay-expired/closed HTTP session (410 Gone on both /h/up
		// and /h/down): guaranteed undelivered, so Status, WriteFile, and ExecOut
		// seamlessly discard the stale session and retry once on a fresh dial.
		counters.dropLastSession()
		if _, err := c.Status(ctx, canonical); err != nil {
			t.Fatalf("status after 410: %v", err)
		}
		if counters.dials.Load() != 2 {
			t.Fatalf("after status 410: dials = %d, want 2", counters.dials.Load())
		}

		counters.dropLastSession()
		p := filepath.Join(t.TempDir(), "after410.txt")
		if _, err := c.WriteFile(ctx, WriteRequest{Target: canonical, Path: p, Content: "fresh"}); err != nil {
			t.Fatalf("write after 410: %v", err)
		}
		if counters.dials.Load() != 3 {
			t.Fatalf("after write 410: dials = %d, want 3", counters.dials.Load())
		}

		counters.dropLastSession()
		var out bytes.Buffer
		if res, err := c.ExecOut(ctx, ExecRequest{Target: canonical, Command: "echo ok", OneShot: true}, &out, io.Discard); err != nil || res.Code != 0 {
			t.Fatalf("exec after 410: res=%+v err=%v", res, err)
		}
		if counters.dials.Load() != 4 {
			t.Fatalf("after exec 410: dials = %d, want 4", counters.dials.Load())
		}
	})
}

func TestSessionPoolSecurityIsolation(t *testing.T) {
	base, ag, devFP, counters, _ := startPoolFixture(t, "ws")
	canonical := "alice/" + ag.DeviceID()
	pool := NewSessionPool()
	defer pool.Close()

	// Verify raw token never appears in poolKey formatting.
	baseClient := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, devFP)
	baseClient.SetName("host-a")
	baseClient.SetLabel("label-a")
	baseKey, ok := baseClient.poolKeyFor(canonical)
	if !ok {
		t.Fatal("expected valid poolKey")
	}
	if strings.Contains(fmt.Sprintf("%#v", baseKey), "tok-alice") {
		t.Fatal("raw token leaked into poolKey")
	}

	// Verify every single poolKey dimension changes the key.
	variants := []struct {
		name string
		make func() *Client
	}{
		{"token", func() *Client {
			c := makePinnedClient(t, base, "tok-alice-2", "ws", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}},
		{"relayURL", func() *Client {
			c := makePinnedClient(t, base+"/other", "tok-alice", "ws", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}},
		{"transport", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "http", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}},
		{"identity", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-b", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}},
		{"label", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-b")
			return c
		}},
		{"name", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, devFP)
			c.SetName("host-b")
			c.SetLabel("label-a")
			return c
		}},
		{"pinFP", func() *Client {
			otherFP := seededTestID(t, "other-device").Fingerprint
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, otherFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}},
	}
	for _, v := range variants {
		vk, ok := v.make().poolKeyFor(canonical)
		if !ok {
			t.Fatalf("%s: expected valid key", v.name)
		}
		if vk == baseKey {
			t.Fatalf("dimension %s did not isolate poolKey", v.name)
		}
	}
	if otherTarget := makePinnedClient(t, base, "tok-alice", "ws", "id-a", "alice/other", devFP); true {
		otherTarget.SetName("host-a")
		otherTarget.SetLabel("label-a")
		okKey, ok := otherTarget.poolKeyFor("alice/other")
		if !ok || okKey == baseKey {
			t.Fatal("target dimension did not isolate poolKey")
		}
	}

	// End-to-end verification: different token, identity, label, and name each force a fresh dial.
	ctx := context.Background()
	baseClient.UseSessionPool(pool)
	if _, err := baseClient.Status(ctx, canonical); err != nil {
		t.Fatalf("base status: %v", err)
	}
	wantDials := int64(1)
	for _, v := range []struct {
		name   string
		client *Client
	}{
		{"different_token", func() *Client {
			c := makePinnedClient(t, base, "tok-alice-2", "ws", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}()},
		{"different_identity", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-b", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-a")
			return c
		}()},
		{"different_label", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, devFP)
			c.SetName("host-a")
			c.SetLabel("label-b")
			return c
		}()},
		{"different_name", func() *Client {
			c := makePinnedClient(t, base, "tok-alice", "ws", "id-a", canonical, devFP)
			c.SetName("host-b")
			c.SetLabel("label-a")
			return c
		}()},
	} {
		v.client.UseSessionPool(pool)
		if _, err := v.client.Status(ctx, canonical); err != nil {
			t.Fatalf("%s status: %v", v.name, err)
		}
		wantDials++
		if got := counters.dials.Load(); got != wantDials {
			t.Fatalf("%s reused another caller's pooled conn: dials=%d, want %d", v.name, got, wantDials)
		}
	}

	// Removing pin forces fresh contact -> TrustRequiredError (never reuses old pooled conn).
	if err := baseClient.known.RemoveName(canonical); err != nil {
		t.Fatal(err)
	}
	_, err := baseClient.Status(ctx, canonical)
	var trustErr *TrustRequiredError
	if !errors.As(err, &trustErr) {
		t.Fatalf("after removing pin, status err = %v, want *TrustRequiredError", err)
	}

	// Cross-namespace peerInfo isolation: bob must never see alice's cached peers.
	alicePeers, err := baseClient.Peers(ctx)
	if err != nil || len(alicePeers) != 1 {
		t.Fatalf("alice peers = %v %v", alicePeers, err)
	}
	bob := makePinnedClient(t, base, "tok-bob", "ws", "id-bob", "", "")
	bob.UseSessionPool(pool)
	bobPeers, err := bob.Peers(ctx)
	if err != nil {
		t.Fatalf("bob peers err = %v", err)
	}
	if len(bobPeers) != 0 {
		t.Fatalf("bob leaked alice's cached peers: %v", bobPeers)
	}
}

func TestSessionPoolIdleTTLEviction(t *testing.T) {
	t.Run("deterministic_clock", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		pool := NewSessionPoolWith(PoolOptions{IdleTTL: 30 * time.Second})
		pool.clock = func() time.Time { return now }
		defer pool.Close()

		key := poolKey{relayURL: "ws://r", transport: "ws", target: "alice/a", pinFP: "fp"}
		cc, sc := makeTLSPair(t, "alice/a")
		defer closeTLSConn(sc)
		pool.put(key, cc)

		now = now.Add(29 * time.Second)
		got := pool.get(key)
		if got == nil {
			t.Fatal("expected hit before IdleTTL")
		}
		// Put it back at t=29s (drain simulated unread watcher first by creating a fresh pair).
		closeTLSConn(got.conn)
		cc2, sc2 := makeTLSPair(t, "alice/a")
		defer closeTLSConn(sc2)
		pool.put(key, cc2)

		now = now.Add(30 * time.Second)
		if expired := pool.get(key); expired != nil {
			t.Fatal("got expired connection at IdleTTL")
		}
		if pool.idleCount() != 0 {
			t.Fatalf("idleCount = %d, want 0", pool.idleCount())
		}
		var b [1]byte
		_ = sc2.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := sc2.Read(b[:]); err == nil {
			t.Fatal("expected evicted connection peer read to return EOF/error")
		}
	})

	t.Run("lazy_timer_closes_idle_conn", func(t *testing.T) {
		pool := NewSessionPoolWith(PoolOptions{IdleTTL: 40 * time.Millisecond})
		defer pool.Close()

		key := poolKey{relayURL: "ws://r", transport: "ws", target: "alice/timer", pinFP: "fp"}
		cc, sc := makeTLSPair(t, "alice/timer")
		defer closeTLSConn(sc)
		pool.put(key, cc)

		deadline := time.Now().Add(2 * time.Second)
		for pool.idleCount() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("lazy timer did not evict idle conn; idleCount=%d", pool.idleCount())
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func TestSessionPoolMaxCapEviction(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	pool := NewSessionPoolWith(PoolOptions{
		IdleTTL:       time.Minute,
		MaxIdlePerKey: 2,
		MaxTotalIdle:  4,
	})
	pool.clock = func() time.Time { return now }
	defer pool.Close()

	keyA := poolKey{relayURL: "http://r", transport: "http", target: "alice/a", pinFP: "fp"}
	keyB := poolKey{relayURL: "http://r", transport: "http", target: "alice/b", pinFP: "fp"}
	keyC := poolKey{relayURL: "http://r", transport: "http", target: "alice/c", pinFP: "fp"}

	c1, s1 := makeTLSPair(t, "alice/a")
	defer closeTLSConn(s1)
	c2, s2 := makeTLSPair(t, "alice/a")
	defer closeTLSConn(s2)
	c3, s3 := makeTLSPair(t, "alice/a")
	defer closeTLSConn(s3)

	pool.put(keyA, c1)
	now = now.Add(time.Second)
	pool.put(keyA, c2)
	now = now.Add(time.Second)
	pool.put(keyA, c3)

	if pool.idleCount() != 2 {
		t.Fatalf("after 3 puts on keyA with MaxIdlePerKey=2: idleCount=%d, want 2", pool.idleCount())
	}
	// c1 (oldest) must have been closed.
	_ = s1.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := s1.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected oldest per-key entry c1 to be closed")
	}

	// LIFO check: c3 pops before c2.
	p1 := pool.get(keyA)
	p2 := pool.get(keyA)
	if p1 == nil || p1.conn != c3 || p2 == nil || p2.conn != c2 {
		t.Fatalf("expected LIFO order c3 then c2, got %v then %v", p1, p2)
	}
	// Put c2, c3 back plus 4 more across keyB and keyC to test MaxTotalIdle=4.
	now = now.Add(time.Second)
	pool.put(keyA, c2)
	now = now.Add(time.Second)
	pool.put(keyA, c3)

	var peers []*tls.Conn
	for _, k := range []poolKey{keyB, keyB, keyC, keyC} {
		now = now.Add(time.Second)
		cc, sc := makeTLSPair(t, k.target)
		peers = append(peers, sc)
		pool.put(k, cc)
	}
	defer func() {
		for _, sc := range peers {
			closeTLSConn(sc)
		}
	}()
	if pool.idleCount() != 4 {
		t.Fatalf("idleCount = %d, want 4 (MaxTotalIdle)", pool.idleCount())
	}
	// Both keyA entries (oldest globally) must have been evicted and closed.
	if pool.get(keyA) != nil {
		t.Fatal("expected keyA oldest entries to be globally evicted")
	}
	for _, sc := range []*tls.Conn{s2, s3} {
		_ = sc.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := sc.Read(make([]byte, 1)); err == nil {
			t.Fatal("expected globally evicted peer conn to be closed")
		}
	}
}

func TestSessionPoolPeerCacheHitCloneAndInvalidation(t *testing.T) {
	var (
		mu          sync.Mutex
		aliceDevs   = []string{}
		bobDevs     = []string{"bob-box"}
		aliasTarget = "alice/dev-1"
		peersHits   atomic.Int64
		resolveHits atomic.Int64
		dialHits    atomic.Int64
		authFail    atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authFail.Load() {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/peers":
			peersHits.Add(1)
			if tok == "bob" {
				_ = json.NewEncoder(w).Encode(peerInfo{Namespace: "bob", Devices: bobDevs})
				return
			}
			_ = json.NewEncoder(w).Encode(peerInfo{
				Namespace: "alice",
				Devices:   aliceDevs,
				Aliases:   map[string]string{"dev-1": "desk"},
			})
		case "/resolve":
			resolveHits.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]string{"target": aliasTarget})
		case "/dial":
			dialHits.Add(1)
			http.Error(w, "device not found", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	now := time.Now()
	pool := NewSessionPoolWith(PoolOptions{PeerCacheTTL: 5 * time.Second})
	pool.clock = func() time.Time { return now }
	defer pool.Close()

	alice := NewWith(seededTestID(t, "alice"), transport.NewMemStore(), base, "alice", "ws")
	alice.UseSessionPool(pool)
	bob := NewWith(seededTestID(t, "bob"), transport.NewMemStore(), base, "bob", "ws")
	bob.UseSessionPool(pool)

	ctx := context.Background()
	// Empty peer list must NOT be cached.
	devs, err := alice.Peers(ctx)
	if err != nil || len(devs) != 0 {
		t.Fatalf("empty peers: %v %v", devs, err)
	}
	mu.Lock()
	aliceDevs = []string{"dev-1"}
	mu.Unlock()
	devs, err = alice.Peers(ctx)
	if err != nil || len(devs) != 1 || devs[0] != "dev-1" {
		t.Fatalf("newly registered peers: %v %v", devs, err)
	}
	if peersHits.Load() != 2 {
		t.Fatalf("peersHits = %d, want 2 (empty list must not be cached)", peersHits.Load())
	}

	// Mutating returned slice/map must not corrupt the cached copy.
	devs2, aliases2, err := alice.PeersWithAliases(ctx)
	if err != nil || peersHits.Load() != 2 {
		t.Fatalf("expected cache hit: err=%v hits=%d", err, peersHits.Load())
	}
	devs2[0] = "MUTATED"
	aliases2["dev-1"] = "MUTATED"
	devs3, aliases3, err := alice.PeersWithAliases(ctx)
	if err != nil || devs3[0] != "dev-1" || aliases3["dev-1"] != "desk" {
		t.Fatalf("cache was mutated through caller return values: %v %v %v", devs3, aliases3, err)
	}

	// Bob caches separately; invalidating alice/dev-1 must leave bob's cache intact.
	if _, err := bob.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if peersHits.Load() != 3 {
		t.Fatalf("peersHits = %d, want 3", peersHits.Load())
	}
	pool.Invalidate("alice/dev-1")
	if _, err := bob.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if peersHits.Load() != 3 {
		t.Fatalf("invalidating alice/dev-1 evicted bob's peer cache: hits=%d", peersHits.Load())
	}
	if _, err := alice.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if peersHits.Load() != 4 {
		t.Fatalf("invalidating alice/dev-1 did not evict alice's peer cache: hits=%d", peersHits.Load())
	}

	// Resolve cache hit + PinServer bypasses stale cache.
	gotTarget, err := alice.resolve(ctx, "desk")
	if err != nil || gotTarget != "alice/dev-1" || resolveHits.Load() != 1 {
		t.Fatalf("resolve 1: %q %v hits=%d", gotTarget, err, resolveHits.Load())
	}
	mu.Lock()
	aliasTarget = "alice/dev-2"
	mu.Unlock()
	if gotTarget, err := alice.resolve(ctx, "desk"); err != nil || gotTarget != "alice/dev-1" || resolveHits.Load() != 1 {
		t.Fatalf("resolve 2 should hit cache: %q %v hits=%d", gotTarget, err, resolveHits.Load())
	}
	fp := seededTestID(t, "dev2").Fingerprint
	pinnedTarget, err := alice.PinServer(ctx, "desk", fp, false)
	if err != nil || pinnedTarget != "alice/dev-2" || resolveHits.Load() != 2 {
		t.Fatalf("PinServer must resolve fresh: %q %v hits=%d", pinnedTarget, err, resolveHits.Load())
	}

	// Dial 404 automatically invalidates cached resolve & peers.
	if _, _, err := alice.dialTarget(ctx, "desk"); err == nil {
		t.Fatal("expected dial 404 error")
	}
	if resolveHits.Load() < 3 {
		t.Fatalf("expected bare alias re-resolve after cached dial 404, hits=%d", resolveHits.Load())
	}
	if _, err := alice.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if peersHits.Load() != 5 {
		t.Fatalf("dial 404 did not invalidate alice peer cache: hits=%d, want 5", peersHits.Load())
	}

	// 401 invalidates entire scope.
	authFail.Store(true)
	if _, err := alice.resolve(ctx, "fresh-name"); err == nil {
		t.Fatal("expected 401 resolve error")
	}
	authFail.Store(false)
	if _, err := alice.Peers(ctx); err != nil {
		t.Fatal(err)
	}
	if peersHits.Load() != 6 {
		t.Fatalf("401 did not invalidate scope peer cache: hits=%d, want 6", peersHits.Load())
	}
}

func TestSessionPoolCloseAndConcurrentRace(t *testing.T) {
	base, ag, devFP, _, _ := startPoolFixture(t, "ws")
	canonical := "alice/" + ag.DeviceID()
	pool := NewSessionPoolWith(PoolOptions{
		IdleTTL:       10 * time.Second,
		MaxIdlePerKey: 2,
		MaxTotalIdle:  4,
		PeerCacheTTL:  2 * time.Second,
	})
	c := makePinnedClient(t, base, "tok-alice", "ws", "race-ctrl", canonical, devFP)
	c.UseSessionPool(pool)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for g := range 6 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 5 {
				switch (id + i) % 3 {
				case 0:
					if _, err := c.Status(ctx, canonical); err != nil {
						t.Errorf("g%d i%d status: %v", id, i, err)
					}
				case 1:
					var out bytes.Buffer
					if res, err := c.ExecOut(ctx, ExecRequest{Target: canonical, Command: "echo ok", OneShot: true}, &out, io.Discard); err != nil || res.Code != 0 {
						t.Errorf("g%d i%d exec: %+v %v", id, i, res, err)
					}
				case 2:
					if _, err := c.Peers(ctx); err != nil {
						t.Errorf("g%d i%d peers: %v", id, i, err)
					}
				}
				if i == 2 && id == 0 {
					pool.Invalidate(canonical)
				}
			}
		}(g)
	}
	// Close pool while workers are in flight: must not deadlock or race.
	time.Sleep(30 * time.Millisecond)
	pool.Close()
	wg.Wait()

	if pool.idleCount() != 0 {
		t.Fatalf("idleCount after Close = %d, want 0", pool.idleCount())
	}
	// Post-close calls still work via fresh dials without re-populating the pool.
	if _, err := c.Status(ctx, canonical); err != nil {
		t.Fatalf("post-close status: %v", err)
	}
	if pool.idleCount() != 0 {
		t.Fatalf("closed pool retained connection: idleCount=%d", pool.idleCount())
	}
}

// startDelayProxy creates a local FIFO TCP relay adding rtt/2 in each direction
// so benchmarks can measure exact WAN round-trip savings deterministically.
func startDelayProxy(tb testing.TB, targetAddr string, rtt time.Duration) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	var (
		mu    sync.Mutex
		conns []net.Conn
		wg    sync.WaitGroup
	)
	track := func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
	}
	tb.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
		wg.Wait()
	})

	half := rtt / 2
	pipe := func(dst, src net.Conn) {
		defer wg.Done()
		defer dst.Close()
		type chunk struct {
			data  []byte
			ready time.Time
		}
		ch := make(chan chunk, 256)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range ch {
				if wait := time.Until(item.ready); wait > 0 {
					time.Sleep(wait)
				}
				if _, err := dst.Write(item.data); err != nil {
					_ = src.Close()
					return
				}
			}
		}()
		buf := make([]byte, 32<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				cp := append([]byte(nil), buf[:n]...)
				ch <- chunk{data: cp, ready: time.Now().Add(half)}
			}
			if err != nil {
				close(ch)
				return
			}
		}
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			in, err := ln.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", targetAddr)
			if err != nil {
				_ = in.Close()
				continue
			}
			track(in)
			track(out)
			wg.Add(2)
			go pipe(out, in)
			go pipe(in, out)
		}
	}()
	return ln.Addr().String()
}

func BenchmarkClientConsecutiveRPCs(b *testing.B) {
	for _, tr := range []string{"ws", "http"} {
		for _, rtt := range []time.Duration{0, 25 * time.Millisecond} {
			for _, pooled := range []bool{false, true} {
				mode := "cold"
				if pooled {
					mode = "warm_pool"
				}
				name := fmt.Sprintf("%s/rtt=%s/%s", tr, rtt, mode)
				b.Run(name, func(b *testing.B) {
					base, ag, devFP, counters, srv := startPoolFixture(b, tr)
					canonical := "alice/" + ag.DeviceID()
					dialBase := base
					if rtt > 0 {
						proxyAddr := startDelayProxy(b, srv.Listener.Addr().String(), rtt)
						if tr == "ws" {
							dialBase = "ws://" + proxyAddr
						} else {
							dialBase = "http://" + proxyAddr
						}
					}
					c := makePinnedClient(b, dialBase, "tok-alice", tr, "bench-ctrl", canonical, devFP)
					if pooled {
						pool := NewSessionPoolWith(PoolOptions{
							IdleTTL:      time.Minute,
							PeerCacheTTL: time.Minute,
						})
						b.Cleanup(pool.Close)
						c.UseSessionPool(pool)
					}
					ctx := context.Background()
					// Warm up pairing (and for warm_pool, establish the reusable session once).
					if _, err := c.Status(ctx, "home-pc"); err != nil {
						b.Fatalf("warmup status: %v", err)
					}
					counters.reset()
					b.ResetTimer()
					for range b.N {
						if _, err := c.Status(ctx, "home-pc"); err != nil {
							b.Fatalf("status: %v", err)
						}
					}
					b.StopTimer()
					b.ReportMetric(float64(counters.dials.Load())/float64(b.N), "dials/op")
					b.ReportMetric(float64(counters.resolves.Load())/float64(b.N), "resolves/op")
				})
			}
		}
	}
}

func TestSingleAttemptPoolDoesNotReplayAStaleHTTPLease(t *testing.T) {
	for _, op := range []string{"exec", "status"} {
		t.Run(op, func(t *testing.T) {
			base, ag, fp, counters, _ := startPoolFixture(t, "http")
			target := "alice/" + ag.DeviceID()
			c := makePinnedClient(t, base, "tok-alice", "http", "controller", target, fp)
			pool := NewSessionPool()
			defer pool.Close()
			c.UseSingleAttemptPool(pool)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if _, err := c.Status(ctx, target); err != nil {
				t.Fatal(err)
			}
			counters.dropLastSession()
			var err error
			if op == "exec" {
				_, err = c.ExecTo(ctx, ExecRequest{Target: target, Command: "printf fixture", OneShot: true}, io.Discard, io.Discard)
			} else {
				_, err = c.Status(ctx, target)
			}
			if !errors.Is(err, ErrOutcomeUnknown) || counters.dials.Load() != 1 || pool.idleCount() != 0 {
				t.Fatalf("stale %s: err=%v dials=%d idle=%d", op, err, counters.dials.Load(), pool.idleCount())
			}
		})
	}
}
