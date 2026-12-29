package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wanctl/internal/localuser"
	"wanctl/internal/pluginhost"
	"wanctl/internal/policy"
	"wanctl/internal/protocol"
	"wanctl/internal/relay"
	"wanctl/internal/sessionauth"
	"wanctl/internal/transport"
)

func extensionAgent(t *testing.T) *Agent {
	t.Helper()
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	a, err := New(Options{Mode: policy.ModeBypass, AutoYes: true, Name: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	return a
}

func TestExtensionRequiresPairedOwnerOnDedicatedSession(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires an ordinary identity")
	}
	a := extensionAgent(t)
	id, err := transport.IdentityFromSeed(bytes.Repeat([]byte{4}, 32), "test-controller")
	if err != nil {
		t.Fatal(err)
	}
	fp := id.Fingerprint
	ctx := t.Context()
	owner := sessionauth.Open{Op: "open", ExtensionSource: "controller", Session: "session", URL: "/session/session",
		CallerNamespace: "lab", OwnerNamespace: "lab", Capabilities: sessionauth.FullCapabilities, Device: a.DeviceID()}
	denied := func(auth sessionauth.Open) {
		t.Helper()
		if _, err := a.extensionPeer(ctx, auth, fp); !errors.Is(err, pluginhost.ErrDenied) {
			t.Fatalf("expected extension denial, got %v", err)
		}
	}
	denied(owner) // --yes must never pair implicitly in the extension protocol
	if err := a.known.Add(fp, "controller"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.extensionPeer(ctx, owner, fp); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*sessionauth.Open){
		func(a *sessionauth.Open) { a.ExtensionSource = "" },
		func(a *sessionauth.Open) { a.ExtensionSource = "portal" },
		func(a *sessionauth.Open) { a.ExtensionSource = "workspace" },
		func(a *sessionauth.Open) { a.URL = "/session/other" },
		func(a *sessionauth.Open) { a.CallerNamespace = "shared" },
		func(a *sessionauth.Open) { a.Capabilities = sessionauth.UseCapabilities },
		func(a *sessionauth.Open) {
			a.GrantID, a.CredentialID, a.ControllerFingerprint = "grant", "scoped", fp
			a.Capabilities, a.ExpiresAt = sessionauth.UseCapabilities, time.Now().Add(time.Minute)
		},
		func(a *sessionauth.Open) {
			a.GrantID, a.CredentialID, a.ExecOnly = "grant", "scoped", "allowed"
			a.Capabilities, a.ExpiresAt = sessionauth.Exec, time.Now().Add(time.Minute)
		},
	} {
		auth := owner
		mutate(&auth)
		denied(auth)
	}
	if err := a.portalAdmins.Add(fp); err != nil {
		t.Fatal(err)
	}
	denied(owner)
	a.setApprover(policy.AllowApprover{})
	if allowed, _ := a.gate(policy.Request{Kind: policy.KindNetworkConnect}); allowed {
		t.Fatal("ordinary approval path authorized a network capability")
	}
	msg := a.handleConsoleRPC(protocol.Message{Kind: protocol.KindRuleAdd, RuleKind: protocol.NetworkConnect, Scope: "global", Pattern: "127.0.0.1:80"})
	if msg.Kind != protocol.KindRuleAdd || len(msg.Data) == 0 || a.engine.NetworkAllowed("127.0.0.1:80") {
		t.Fatal("Portal added a network rule")
	}
}

func TestExtensionResolvesOnlyApprovedNamesToApprovedIPs(t *testing.T) {
	a := extensionAgent(t)
	const host = "db.example:8080"
	allow := func(dst string) {
		t.Helper()
		if err := a.engine.Add(policy.Rule{Kind: policy.KindNetworkConnect, Scope: policy.ScopeGlobal, Pattern: dst}); err != nil {
			t.Fatal(err)
		}
	}
	pinned := netip.MustParseAddr("192.0.2.8")
	other := netip.MustParseAddr("192.0.2.9")
	calls := 0
	answers := []netip.Addr{pinned}
	resolve := func(_ context.Context, network, name string) ([]netip.Addr, error) {
		calls++
		if network != "ip" || name != "db.example" {
			t.Fatal("resolver received unapproved input")
		}
		return answers, nil
	}
	deny := func(name string) {
		t.Helper()
		if _, err := a.resolveTunnel(t.Context(), name, resolve); !errors.Is(err, pluginhost.ErrDenied) {
			t.Fatal("inexact resolution escaped approval")
		}
	}
	deny(host)
	if calls != 0 {
		t.Fatal("unapproved destination triggered DNS")
	}
	allow(host)
	deny(host)
	allow("192.0.2.8:8080")
	answers = []netip.Addr{other, pinned}
	got, err := a.resolveTunnel(t.Context(), host, resolve)
	if err != nil || got.IP != pinned || got.Port != 8080 || got.Host != "db.example" || calls != 2 {
		t.Fatal("failed to select the exact approved resolution")
	}
	answers = []netip.Addr{other}
	deny(host) // DNS changed between opens
	deny("db.example:8081")
	deny("alias.example:8080")
	deny("*.example:8080")
	if calls != 3 {
		t.Fatal("unapproved alias or port triggered DNS")
	}
	literal, err := a.resolveTunnel(t.Context(), "192.0.2.8:8080", resolve)
	if err != nil || literal.IP != pinned || calls != 3 {
		t.Fatal("literal was resolved again")
	}
}

// The only test substitution is the actual inert Host selected for a service
// account. The test process does not need to elevate or introduce production
// identity overrides. The external CLI negotiates with a real relay and agent.
func TestDisabledHostRefusesTunnelCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds CLI")
	}
	t.Setenv("WANCTL_CONFIG_DIR", t.TempDir())
	t.Setenv("WANCTL_PLUGIN_ENABLE", "1")
	t.Setenv("WANCTL_TELEMETRY", "off")
	t.Setenv("WANCTL_LAN_DIRECT", "off")
	key := rand.Text()
	broker := relay.New(relay.EnvTokenStore(key + ":lab"))
	defer broker.Close()
	srv := httptest.NewServer(broker.Handler())
	defer srv.Close()
	base := "ws" + strings.TrimPrefix(srv.URL, "http")
	a, err := New(Options{RelayURL: base, Token: key, Name: "fixture", AutoYes: true, Mode: policy.ModeBypass})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if !localuser.Ordinary() {
		if _, ok := a.extensions.host.(pluginhost.DisabledHost); !ok {
			t.Fatal("agent selected a live privileged host")
		}
	}
	a.extensions.host = pluginhost.DisabledHost{}
	if err := a.engine.Add(policy.Rule{Kind: policy.KindNetworkConnect, Pattern: "127.0.0.1:8080", Scope: policy.ScopeGlobal}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	go a.Run(ctx)
	waitAgentRegistered(t, base, key, a.DeviceID())
	bin := filepath.Join(t.TempDir(), "wanctl")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Fatalf("build: %s %v", out, err)
	}
	env := append(os.Environ(), "WANCTL_CONFIG_DIR="+t.TempDir(), "WANCTL_PROFILE=default", "WANCTL_RELAY="+base,
		"WANCTL_TOKEN="+key, "WANCTL_TRANSPORT=ws", "WANCTL_PROXY=none", "WANCTL_WORKSPACE=", "WANCTL_SOCKS_PASSWORD="+rand.Text())
	run := func(wantErr error, args ...string) {
		t.Helper()
		req, stop := context.WithTimeout(ctx, 12*time.Second)
		defer stop()
		c := exec.CommandContext(req, bin, args...)
		c.Env = env
		out, err := c.CombinedOutput()
		if (err != nil) != (wantErr != nil) || wantErr != nil && !bytes.Contains(out, []byte(wantErr.Error())) {
			t.Fatalf("%s: got %v, want %v", args[0], err, wantErr)
		}
	}
	target := "lab/" + a.DeviceID()
	run(nil, "trust", "server", "--target", target, "--fingerprint", a.id.Fingerprint)
	run(nil, "pair", target)
	run(pluginhost.ErrPrivilegedHostDisabled, "tunnel", "--target", target, "-L", "8123:127.0.0.1:8080")
	run(pluginhost.ErrPrivilegedHostDisabled, "tunnel", "--target", target, "-D", "8123")
	run(nil, "status", "--target", target)
	if len(a.extensions.slots) != 0 {
		t.Fatal("disabled host admitted work")
	}
}

func TestNetworkReapprovalCannotResurrectAnActiveGrant(t *testing.T) {
	if !localuser.Ordinary() {
		t.Skip("requires ordinary user")
	}
	a := extensionAgent(t)
	auth := sessionauth.Open{ExtensionSource: "controller", Session: "lab-session", Device: a.DeviceID(),
		OwnerNamespace: "lab", CallerNamespace: "lab", Capabilities: sessionauth.FullCapabilities}
	const fp = "test-controller"
	if err := a.known.Add(fp, "controller"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	peer, err := a.extensionPeer(ctx, auth, fp)
	if err != nil {
		t.Fatal(err)
	}
	dst := pluginhost.Destination{Host: "127.0.0.1", Port: 8080, IP: netip.MustParseAddr("127.0.0.1")}
	rule := policy.Rule{Kind: policy.KindNetworkConnect, Scope: policy.ScopeGlobal, Pattern: dst.Requested()}
	if err := a.engine.Add(rule); err != nil {
		t.Fatal(err)
	}
	r := pluginhost.OpenRequest{RequestID: "recheck", Plugin: "tunnel", Method: "connect", Resource: dst.Endpoint().String(),
		Deadline: time.Now().Add(time.Minute), Forward: pluginhost.Forward{Mode: "-L", Network: "tcp", Bind: netip.MustParseAddrPort("127.0.0.1:8888"), Target: dst}}
	grant, err := a.extensions.gate.Admit(ctx, peer, r)
	if err != nil {
		t.Fatal(err)
	}
	defer a.extensions.gate.Revoke(grant.ID())
	// Remove and re-add before the next active-stream policy tick.
	if err := a.engine.Remove(0); err != nil {
		t.Fatal(err)
	}
	if err := a.engine.Add(rule); err != nil {
		t.Fatal(err)
	}
	if a.extensions.gate.Recheck(ctx, grant) == nil {
		t.Fatal("the old operation survived a revoke and reapproval")
	}
	fresh, err := a.extensions.gate.Admit(ctx, peer, r)
	if err != nil {
		t.Fatal("new approval did not admit a new operation")
	}
	a.extensions.gate.Revoke(fresh.ID())
}
