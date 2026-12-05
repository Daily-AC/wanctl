package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/agent"
	"wanctl/internal/mcpauth"
	"wanctl/internal/policy"
	"wanctl/internal/relay"
	"wanctl/internal/transport"
)

func TestMCPHostedSessionPoolReuseIsolationAndTeardown(t *testing.T) {
	previous := sessions
	t.Cleanup(func() { sessions = previous })

	var dials, resolves atomic.Int64
	r := relay.New(relay.EnvTokenStore("tok-alice:alice,tok-alice-2:alice"))
	relayHandler := r.Handler()
	relayServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/dial", "/h/dial":
			dials.Add(1)
		case "/resolve":
			resolves.Add(1)
		}
		relayHandler.ServeHTTP(w, req)
	}))
	t.Cleanup(relayServer.Close)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	ag, err := agent.New(agent.Options{
		RelayURL:  relayServer.URL,
		Token:     "tok-alice",
		Name:      "mcp-box",
		AutoYes:   true,
		Mode:      policy.ModeBypass,
		Transport: "http",
	})
	if err != nil {
		t.Fatal(err)
	}
	devID, err := transport.LoadOrCreateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); ag.Close() })
	go ag.Run(ctx)

	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_RELAY", relayServer.URL)
	t.Setenv("WANCTL_TRANSPORT", "http")
	probe := &oauthProbe{live: true}
	h, err := Handler(Options{
		Seed:         []byte(testSeed),
		EndpointPath: "/mcp",
		OAuth: &OAuthConfig{
			ResourceMetadataURL: "https://relay.example/.well-known/oauth-protected-resource",
			Live:                func(string, string) bool { return probe.live },
			Revoke:              func(string, string) error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	access1, claim1, err := mcpauth.SealAccess([]byte(testSeed), "alice", "tok-alice", "client-1", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	access2, _, err := mcpauth.SealAccess([]byte(testSeed), "alice", "tok-alice-2", "client-2", time.Now(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	c, hint := sessions.oauthSession(claim1).client()
	if hint != nil {
		t.Fatal(toolText(hint))
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		devs, e := c.Peers(ctx)
		if e == nil && len(devs) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent registration timeout: %v", e)
		}
		time.Sleep(10 * time.Millisecond)
	}
	target := "alice/" + ag.DeviceID()
	if _, err := c.PinServer(ctx, target, devID.Fingerprint, false); err != nil {
		t.Fatal(err)
	}
	dials.Store(0)
	resolves.Store(0)

	call := func(access, name string, args map[string]any) (string, bool) {
		t.Helper()
		sid := openSession(t, h, access)
		body, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		rr, out := rpc(t, h, access, sid, string(body))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: HTTP %d %s", name, rr.Code, rr.Body.String())
		}
		res := out["result"].(map[string]any)
		isErr, _ := res["isError"].(bool)
		var text strings.Builder
		for _, item := range res["content"].([]any) {
			if s, ok := item.(map[string]any)["text"].(string); ok {
				text.WriteString(s)
			}
		}
		return text.String(), isErr
	}

	file := filepath.Join(t.TempDir(), "note.txt")
	for _, step := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"wanctl_exec", map[string]any{"target": target, "command": "echo first", "oneshot": true}, "first"},
		{"wanctl_write", map[string]any{"target": target, "path": file, "content": "hello"}, "created"},
		{"wanctl_edit", map[string]any{"target": target, "path": file, "old": "hello", "new": "pooled"}, "replaced 1"},
		{"wanctl_read", map[string]any{"target": target, "path": file}, "pooled"},
		{"wanctl_logs", map[string]any{"target": target, "limit": 2}, ""},
	} {
		out, isErr := call(access1, step.name, step.args)
		if isErr {
			t.Fatalf("%s failed: %s", step.name, out)
		}
		if step.want != "" && !strings.Contains(out, step.want) {
			t.Fatalf("%s = %q, want %q", step.name, out, step.want)
		}
	}
	if got := dials.Load(); got != 1 {
		t.Fatalf("5 consecutive hosted MCP tool calls performed %d dials, want 1", got)
	}
	if got := resolves.Load(); got != 1 {
		t.Fatalf("5 consecutive hosted MCP tool calls performed %d resolves, want 1", got)
	}

	// Second OAuth bearer gets an isolated SessionPool and must dial independently.
	if out, isErr := call(access2, "wanctl_exec", map[string]any{"target": target, "command": "echo second", "oneshot": true}); isErr || !strings.Contains(out, "second") {
		t.Fatalf("access2 exec: isErr=%v out=%s", isErr, out)
	}
	if got := dials.Load(); got != 2 {
		t.Fatalf("second OAuth bearer reused first bearer's pooled conn: dials=%d, want 2", got)
	}

	// ForgetPinnedDevice invalidates pooled connections immediately and forces first-contact trust.
	ForgetPinnedDevice("alice", ag.DeviceID())
	out, isErr := call(access1, "wanctl_exec", map[string]any{"target": target, "command": "echo after-forget", "oneshot": true})
	if !isErr || !strings.Contains(out, "DEVICE IDENTITY CONFIRMATION REQUIRED") {
		t.Fatalf("after ForgetPinnedDevice: isErr=%v out=%s", isErr, out)
	}

	// Revoking the OAuth grant returns 401 and tears down the remoteSession & its pool.
	probe.live = false
	rr, _ := rpc(t, h, access1, "", initializeBody)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("revoked bearer status = %d, want 401", rr.Code)
	}
	sessions.mu.Lock()
	_, stillPresent := sessions.m["oauth:"+claim1.JTI]
	sessions.mu.Unlock()
	if stillPresent {
		t.Fatal("revoked OAuth session was not dropped and closed")
	}

	// Sweep closes remaining expired remoteSession pools cleanly.
	now := time.Now().Add(sessionIdle + time.Minute)
	sessions.clock = func() time.Time { return now }
	sessions.sweep()
	sessions.mu.Lock()
	rem := len(sessions.m)
	sessions.mu.Unlock()
	if rem != 0 {
		t.Fatalf("after sweep: %d remoteSessions remain, want 0", rem)
	}
}
