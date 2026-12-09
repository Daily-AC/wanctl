package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wanctl/internal/client"
	"wanctl/internal/delegation"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/relay/upstream"
	"wanctl/internal/transport"
)

type satDelegationTokenStore struct {
	ownerTok     string
	delegatedTok string
	delegatedFP  string
	grantID      string
	deviceID     func() string
}

func (s *satDelegationTokenStore) Resolve(tok string) (string, bool) {
	if tok == s.ownerTok {
		return "alice", true
	}
	return "", false
}

func (s *satDelegationTokenStore) ResolveAccess(tok string) (delegation.Access, bool) {
	if tok == s.ownerTok {
		return delegation.Access{Namespace: "alice", CredentialID: relay.HashToken(tok)}, true
	}
	if tok == s.delegatedTok && s.deviceID != nil && s.deviceID() != "" {
		return delegation.Access{
			Namespace:             "alice",
			Delegated:             true,
			GrantID:               s.grantID,
			CredentialID:          relay.HashToken(tok),
			ControllerFingerprint: s.delegatedFP,
			Devices:               []delegation.Device{{Namespace: "alice", ID: s.deviceID()}},
			ExpiresAt:             time.Now().Add(10 * time.Minute),
		}, true
	}
	return delegation.Access{}, false
}

// TestAgentOnSatelliteChecksWorkspaceAndDelegationAgainstSatellite verifies
// that when an agent's configured RelayURL is primary while its active routed
// node is a satellite (ls), both /agent/workspace-check and /agent/delegation-check
// are sent to the satellite where the live session lease resides (not primary).
func TestAgentOnSatelliteChecksWorkspaceAndDelegationAgainstSatellite(t *testing.T) {
	const secret = "secret-secret-secret-secret-32bytes"

	ctlID, err := transport.IdentityFromSeed([]byte(strings.Repeat("s", 32)), "sat-ctl")
	if err != nil {
		t.Fatal(err)
	}

	var devID atomic.Value
	devID.Store("")
	tokStore := &satDelegationTokenStore{
		ownerTok:     "alice-owner-tok",
		delegatedTok: "wfd_sat_delegation_token_0001",
		delegatedFP:  ctlID.Fingerprint,
		grantID:      "grant-sat-1",
		deviceID: func() string {
			v, _ := devID.Load().(string)
			return v
		},
	}

	var primaryCheckHits atomic.Int32
	primary := relay.New(tokStore)
	primary.SetAdminSecret(secret)
	primaryHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/agent/workspace-check" || r.URL.Path == "/agent/delegation-check" {
			primaryCheckHits.Add(1)
		}
		primary.Handler().ServeHTTP(w, r)
	})
	primarySrv := httptest.NewServer(primaryHandler)
	defer primarySrv.Close()
	primary.SetNodeInfo("tchk", "hk", primarySrv.URL)

	var satWorkspaceChecks atomic.Int32
	var satDelegationChecks atomic.Int32
	sat := relay.New(upstream.New(primarySrv.URL, secret))
	sat.SetAdminSecret(secret)
	sat.SetUpstreamRelay(primarySrv.URL, secret)
	satHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/agent/workspace-check":
			satWorkspaceChecks.Add(1)
		case "/agent/delegation-check":
			satDelegationChecks.Add(1)
		}
		sat.Handler().ServeHTTP(w, r)
	})
	satSrv := httptest.NewServer(satHandler)
	defer satSrv.Close()
	sat.SetNodeInfo("ls", "cn", satSrv.URL)
	sat.StartSatellite()
	defer sat.StopSatellite()

	// Start agent with RelayURL = primarySrv, pinned to satellite node "ls".
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	ag, err := New(Options{
		RelayURL:  primarySrv.URL,
		RelayNode: "ls",
		Token:     tokStore.ownerTok,
		Name:      "sat-worker",
		Transport: "http",
		Mode:      policy.ModeBypass,
	})
	if err != nil {
		t.Fatal(err)
	}
	devID.Store(ag.DeviceID())
	if err := ag.known.Add(ctlID.Fingerprint, "sat-ctl"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer func() { cancel(); ag.Close() }()
	go ag.Run(ctx)

	// Wait for primary /resolve to route agent to satellite ls.
	target := "alice/" + ag.DeviceID()
	deadline := time.Now().Add(5 * time.Second)
	routed := false
	for time.Now().Before(deadline) {
		req, _ := http.NewRequest(http.MethodGet, primarySrv.URL+"/resolve?target="+target, nil)
		req.Header.Set("Authorization", "Bearer "+tokStore.ownerTok)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			var res protocol.NodeResolveResponse
			_ = json.NewDecoder(resp.Body).Decode(&res)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK && res.NodeURL == satSrv.URL {
				routed = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !routed {
		t.Fatal("agent did not route onto satellite ls")
	}

	known := transport.NewMemStore()
	if err := known.Pin(target, ag.id.Fingerprint, false); err != nil {
		t.Fatal(err)
	}

	// 1. Reusable workspace over satellite must check /agent/workspace-check against satellite ls.
	ownerCli := client.NewWith(ctlID, known, primarySrv.URL, tokStore.ownerTok, "http")
	link := client.NewWorkspaceLink()
	defer link.Close()
	ownerCli.UseWorkspaceLink(link)
	ref, err := ownerCli.PrepareWorkspace(ctx, target)
	if err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	workDir := t.TempDir()
	if _, err := ownerCli.Workspace(ctx, ref, "open", protocol.Message{Path: workDir}); err != nil {
		t.Fatalf("Workspace open over satellite failed: %v (primaryChecks=%d satWorkspaceChecks=%d)",
			err, primaryCheckHits.Load(), satWorkspaceChecks.Load())
	}
	if satWorkspaceChecks.Load() == 0 {
		t.Fatal("expected /agent/workspace-check to hit satellite relay")
	}

	// 2. Delegated token over satellite must check /agent/delegation-check against satellite ls.
	delCli := client.NewWith(ctlID, known, primarySrv.URL, tokStore.delegatedTok, "http")
	var out, errOut strings.Builder
	code, err := delCli.ExecTo(ctx, client.ExecRequest{
		Target:  target,
		Command: "echo sat-delegated-ok",
		OneShot: true,
	}, &out, &errOut)
	if err != nil || code != 0 || strings.TrimSpace(out.String()) != "sat-delegated-ok" {
		t.Fatalf("delegated Exec over satellite = code=%d out=%q errOut=%q err=%v (primaryChecks=%d satDelegationChecks=%d)",
			code, out.String(), errOut.String(), err, primaryCheckHits.Load(), satDelegationChecks.Load())
	}
	if satDelegationChecks.Load() == 0 {
		t.Fatal("expected /agent/delegation-check to hit satellite relay")
	}
	if primaryCheckHits.Load() != 0 {
		t.Fatalf("agent sent %d session checks to primary instead of active satellite", primaryCheckHits.Load())
	}
}
