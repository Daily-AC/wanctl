package client

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/transport"
)

func TestClientCrossNodeFollowExecAndFileTransfer(t *testing.T) {
	for _, tr := range []string{"http", "ws"} {
		t.Run(tr, func(t *testing.T) {
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			const adminSecret = "secret-secret-secret-secret-32bytes"

			primary := relay.New(relay.EnvTokenStore("tok:alice"))
			primary.SetAdminSecret(adminSecret)
			primarySrv := httptest.NewServer(primary.Handler())
			defer primarySrv.Close()
			primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

			upStore := upstream.New(primarySrv.URL, adminSecret)
			sat := relay.New(upStore)
			sat.SetAdminSecret(adminSecret)
			sat.SetUpstreamRelay(primarySrv.URL, adminSecret)
			satSrv := httptest.NewServer(sat.Handler())
			defer satSrv.Close()
			sat.SetNodeInfo("ls", "cn", satSrv.URL)
			sat.StartSatellite()
			defer sat.StopSatellite()

			// Agent connects ONLY to satellite ls.
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			ag, err := agent.New(agent.Options{
				RelayURL:  satSrv.URL,
				Token:     "tok",
				Name:      "sat-box",
				Transport: tr,
				AutoYes:   true,
				Mode:      policy.ModeBypass,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ag.Close)
			agCtx, agCancel := context.WithCancel(context.Background())
			defer agCancel()
			go ag.Run(agCtx)

			// Wait for primary to know sat-box is live on ls.
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target=sat-box", nil)
				req.Header.Set("Authorization", "Bearer tok")
				resp, err := http.DefaultClient.Do(req)
				if err == nil {
					var res protocol.NodeResolveResponse
					_ = json.NewDecoder(resp.Body).Decode(&res)
					resp.Body.Close()
					if resp.StatusCode == http.StatusOK && res.NodeURL == satSrv.URL {
						break
					}
				}
				time.Sleep(25 * time.Millisecond)
			}

			// Controller points at primary tchk, with SessionPool enabled, and executes + transfers files.
			t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
			c := NewWith(seededTestID(t, "ctrl"), transport.NewMemStore(), primarySrv.URL, "tok", tr)
			pool := NewSessionPool()
			defer pool.Close()
			c.UseSessionPool(pool)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// First trust server on canonical target.
			_, err = c.ExecTo(ctx, ExecRequest{Target: "sat-box", Command: "echo hi", OneShot: true}, new(bytes.Buffer), new(bytes.Buffer))
			var trustReq *TrustRequiredError
			if err != nil {
				if tre, ok := err.(*TrustRequiredError); ok {
					trustReq = tre
				} else {
					t.Fatalf("expected TrustRequiredError, got %v", err)
				}
			} else {
				t.Fatal("expected TrustRequiredError on untrusted device")
			}
			if _, err := c.PinServer(ctx, trustReq.Target, trustReq.Fingerprint, false); err != nil {
				t.Fatalf("PinServer: %v", err)
			}

			var stdout, stderr bytes.Buffer
			code, err := c.ExecTo(ctx, ExecRequest{Target: "sat-box", Command: "echo cross-node-ok", OneShot: true}, &stdout, &stderr)
			if err != nil || code != 0 || !strings.Contains(stdout.String(), "cross-node-ok") {
				t.Fatalf("cross-node exec failed: code=%d err=%v out=%q errOut=%q", code, err, stdout.String(), stderr.String())
			}

			// File push + pull over cross-node follow (including compressible payload >64 KiB).
			tmpDir := t.TempDir()
			remotePath := filepath.Join(tmpDir, "remote.txt")
			pulledPath := filepath.Join(tmpDir, "pulled.txt")
			payload := bytes.Repeat([]byte("wanctl-cross-node-file-"), 4096)
			if err := c.PushBytes(ctx, "sat-box", remotePath, payload, 0o644); err != nil {
				t.Fatalf("cross-node PushBytes: %v", err)
			}
			if err := c.Pull(ctx, "sat-box", remotePath, pulledPath); err != nil {
				t.Fatalf("cross-node Pull: %v", err)
			}
			got, err := os.ReadFile(pulledPath)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("pulled mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
			}

			// Verify SessionPool stored the connection under satSrv.URL (not primarySrv.URL).
			if pool.idleCount() == 0 {
				t.Fatal("expected SessionPool to retain idle cross-node connection")
			}
			pool.mu.Lock()
			foundSatKey := false
			for k := range pool.conns {
				if k.relayURL == satSrv.URL {
					foundSatKey = true
				}
			}
			pool.mu.Unlock()
			if !foundSatKey {
				t.Fatalf("expected SessionPool key under satellite URL %s", satSrv.URL)
			}
		})
	}
}

func TestClientCachedNodeURL404InvalidatesAndFollows(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	var targetNode atomic.Value

	primary := relay.New(relay.EnvTokenStore("tok:alice"))
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/resolve" {
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{
				Target:  "alice/box",
				NodeID:  targetNode.Load().(string),
				NodeURL: targetNode.Load().(string),
			})
			return
		}
		primary.Handler().ServeHTTP(w, r)
	}))
	defer primarySrv.Close()

	// Dead/moved node returns 404 device offline on /h/dial.
	oldNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "device offline", http.StatusNotFound)
	}))
	defer oldNode.Close()

	// New node hosts the agent.
	newNode := relay.New(relay.EnvTokenStore("tok:alice"))
	newSrv := httptest.NewServer(newNode.Handler())
	defer newSrv.Close()

	agDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", agDir)
	agID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Options{
		RelayURL:  newSrv.URL,
		Token:     "tok",
		Name:      "box",
		Transport: "http",
		AutoYes:   true,
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	agCtx, agCancel := context.WithCancel(context.Background())
	defer agCancel()
	go ag.Run(agCtx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, newSrv.URL+"/h/peers", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var p struct{ Devices []string }
			_ = json.NewDecoder(resp.Body).Decode(&p)
			resp.Body.Close()
			if len(p.Devices) > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	targetNode.Store(oldNode.URL)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	c := NewWith(seededTestID(t, "ctrl"), transport.NewMemStore(), primarySrv.URL, "tok", "http")
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSessionPool(pool)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Seed stale cache pointing to oldNode.URL.
	canonical, err := c.resolve(ctx, "box")
	if err != nil {
		t.Fatalf("initial resolve: %v", err)
	}
	if err := c.known.Pin(canonical, agID.Fingerprint, false); err != nil {
		t.Fatal(err)
	}

	// Device has now moved to newSrv.URL; primary will return newSrv.URL on re-resolve.
	targetNode.Store(newSrv.URL)

	var stdout, stderr bytes.Buffer
	code, err := c.ExecTo(ctx, ExecRequest{Target: "box", Command: "echo followed-404", OneShot: true}, &stdout, &stderr)
	if err != nil || code != 0 || !strings.Contains(stdout.String(), "followed-404") {
		t.Fatalf("expected 404 invalidation + follow to new node, code=%d err=%v out=%q", code, err, stdout.String())
	}
}

func TestClientEnableNodeRoutingAutoAndPinned(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	fastSat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			w.Write([]byte("ok"))
			return
		}
		_ = json.NewEncoder(w).Encode(peerInfo{Namespace: "alice", Devices: []string{"fast-dev"}})
	}))
	defer fastSat.Close()

	var slowPrimary *httptest.Server
	slowPrimary = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			time.Sleep(35 * time.Millisecond)
			w.Write([]byte("ok"))
		case "/nodes":
			_ = json.NewEncoder(w).Encode(protocol.NodeDirectory{
				DefaultNode: "tchk",
				Nodes: []protocol.RelayNode{
					{ID: "tchk", URL: slowPrimary.URL, Primary: true, Healthy: true},
					{ID: "ls", URL: fastSat.URL, Healthy: true},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(peerInfo{Namespace: "alice", Devices: []string{"slow-dev"}})
		}
	}))
	defer slowPrimary.Close()

	c := NewWith(seededTestID(t, "ctrl"), transport.NewMemStore(), slowPrimary.URL, "tok", "http")
	c.EnableNodeRouting("auto")
	devs, err := c.Peers(context.Background())
	if err != nil || len(devs) != 1 || devs[0] != "fast-dev" {
		t.Fatalf("auto routing expected fastSat fast-dev, got %v err=%v", devs, err)
	}
	nodeID, nodeURL := c.SelectedNode()
	if nodeID != "ls" || nodeURL != fastSat.URL {
		t.Fatalf("SelectedNode = %q (%q), want ls (%q)", nodeID, nodeURL, fastSat.URL)
	}

	c.EnableNodeRouting("tchk")
	devs, err = c.Peers(context.Background())
	if err != nil || len(devs) != 1 || devs[0] != "slow-dev" {
		t.Fatalf("pinned tchk routing expected slow-dev, got %v err=%v", devs, err)
	}
}

func TestClientDeadCachedNodeURLInvalidatesAndFollows(t *testing.T) {
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	var targetNode atomic.Value

	primary := relay.New(relay.EnvTokenStore("tok:alice"))
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/resolve" {
			_ = json.NewEncoder(w).Encode(protocol.NodeResolveResponse{
				Target:  "alice/box",
				NodeID:  targetNode.Load().(string),
				NodeURL: targetNode.Load().(string),
			})
			return
		}
		primary.Handler().ServeHTTP(w, r)
	}))
	defer primarySrv.Close()

	// Dead satellite that will be closed before dialing.
	deadNode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))

	// Live satellite hosting the agent.
	liveNode := relay.New(relay.EnvTokenStore("tok:alice"))
	liveSrv := httptest.NewServer(liveNode.Handler())
	defer liveSrv.Close()

	agDir := t.TempDir()
	t.Setenv("WANCTL_CONFIG_DIR", agDir)
	agID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ag, err := agent.New(agent.Options{
		RelayURL:  liveSrv.URL,
		Token:     "tok",
		Name:      "box",
		Transport: "http",
		AutoYes:   true,
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ag.Close)
	agCtx, agCancel := context.WithCancel(context.Background())
	defer agCancel()
	go ag.Run(agCtx)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, liveSrv.URL+"/h/peers", nil)
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var p struct{ Devices []string }
			_ = json.NewDecoder(resp.Body).Decode(&p)
			resp.Body.Close()
			if len(p.Devices) > 0 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	targetNode.Store(deadNode.URL)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	c := NewWith(seededTestID(t, "ctrl"), transport.NewMemStore(), primarySrv.URL, "tok", "http")
	pool := NewSessionPool()
	defer pool.Close()
	c.UseSessionPool(pool)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Populate route cache with deadNode.URL for canonical target.
	canonical, err := c.resolve(ctx, "box")
	if err != nil {
		t.Fatalf("initial resolve: %v", err)
	}
	if err := c.known.Pin(canonical, agID.Fingerprint, false); err != nil {
		t.Fatal(err)
	}

	// Shut down deadNode completely (connection refused) and point primary to liveSrv.URL.
	deadNode.Close()
	targetNode.Store(liveSrv.URL)

	// Dial canonical target directly (alice/box) — must invalidate dead cached nodeURL and re-resolve!
	var stdout, stderr bytes.Buffer
	code, err := c.ExecTo(ctx, ExecRequest{Target: canonical, Command: "echo recovered-dead-node", OneShot: true}, &stdout, &stderr)
	if err != nil || code != 0 || !strings.Contains(stdout.String(), "recovered-dead-node") {
		t.Fatalf("expected dead cached nodeURL invalidation + follow, code=%d err=%v out=%q", code, err, stdout.String())
	}
}

func TestNormalizeNodeURLSecurityAndPooledProxyUsed(t *testing.T) {
	if got := normalizeNodeURL("http://sat.example.com", "https://primary.example.com"); got != "" {
		t.Fatalf("expected non-loopback http downgrade rejected, got %q", got)
	}
	if got := normalizeNodeURL("http://127.0.0.1:8080", "https://primary.example.com"); got != "http://127.0.0.1:8080" {
		t.Fatalf("expected loopback http allowed, got %q", got)
	}
	if got := normalizeNodeURL("https://sat.example.com/badpath", "https://primary.example.com"); got != "" {
		t.Fatalf("expected non-root path rejected, got %q", got)
	}
	if got := normalizeNodeURL("https://user:pass@sat.example.com", "https://primary.example.com"); got != "" {
		t.Fatalf("expected userinfo rejected, got %q", got)
	}

	t.Setenv("WANCTL_PROXY", "http://127.0.0.1:9999")
	c := &Client{relayURL: "https://primary.example.com"}
	lease := &connLease{key: poolKey{relayURL: "https://sat.example.com"}}
	if !lease.proxyUsed(nil) {
		t.Fatal("lease.proxyUsed(nil) expected true when lease.key.relayURL is set and WANCTL_PROXY is active")
	}
	fallbackLease := &connLease{}
	if fallbackLease.proxyUsed(nil) {
		t.Fatal("empty lease.proxyUsed(nil) expected false")
	}
	if !fallbackLease.proxyUsed(c) {
		t.Fatal("empty lease.proxyUsed(c) expected true via fallback.relayProxyUsed()")
	}
	t.Setenv("WANCTL_PROXY", "none")
	if lease.proxyUsed(c) {
		t.Fatal("lease.proxyUsed expected false when WANCTL_PROXY=none")
	}
}
