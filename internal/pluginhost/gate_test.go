package pluginhost

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"wanctl/internal/sessionauth"
)

func allow(context.Context, Peer, OpenRequest) bool { return true }
func allowPolicy() Policy                           { return Policy{Host: allow, Relay: allow, Device: allow, Approve: allow} }

func authFixture() sessionauth.Open {
	return sessionauth.Open{Op: "open", ExtensionSource: "controller", OwnerNamespace: "test", CallerNamespace: "test", Device: "lab", Session: "session", Capabilities: sessionauth.FullCapabilities}
}

func peerFixture(t *testing.T) Peer {
	t.Helper()
	p, err := AuthenticatedPeer(authFixture(), "lab", "session", "fixture-fp", "controller")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOnlyAuthenticatedOwner(t *testing.T) {
	for _, change := range []func(*sessionauth.Open){
		func(a *sessionauth.Open) { a.ExtensionSource = "" },
		func(a *sessionauth.Open) { a.LANTicket = "not-a-relay-session" },
		func(a *sessionauth.Open) { a.CallerNamespace = "friend" },
		func(a *sessionauth.Open) { a.CallerNamespace = "" },
		func(a *sessionauth.Open) { a.Op = "lan_open" },
		func(a *sessionauth.Open) { a.ControllerFingerprint = "foreign" },
		func(a *sessionauth.Open) { a.Session = "other" },
		func(a *sessionauth.Open) { a.Device = "foreign" },
		func(a *sessionauth.Open) { a.CredentialID = "scoped" },
		func(a *sessionauth.Open) { a.Capabilities = sessionauth.Exec },
		func(a *sessionauth.Open) {
			a.GrantID = "grant"
			a.ControllerFingerprint = "fixture-fp"
			a.CredentialID = "cred"
			a.Capabilities = sessionauth.UseCapabilities
			a.ExpiresAt = time.Now().Add(time.Minute)
		},
		func(a *sessionauth.Open) { a.ExecOnly = "command" },
	} {
		auth := authFixture()
		change(&auth)
		if _, err := AuthenticatedPeer(auth, "lab", "session", "fixture-fp", "controller"); !errors.Is(err, ErrDenied) {
			t.Fatal("accepted invalid identity")
		}
	}
	for _, source := range []string{"portal", "workspace", "unknown", ""} {
		if _, err := AuthenticatedPeer(authFixture(), "lab", "session", "fixture-fp", source); !errors.Is(err, ErrDenied) {
			t.Fatalf("accepted source %s", source)
		}
	}
}

func TestGateRechecksDecisionAndRevokes(t *testing.T) {
	p := peerFixture(t)
	ctx := t.Context()
	a := NewControl(p.device, "console", DesktopTTL, stopped)
	r, err := a.BindDesktop(ctx, p, desktopRequest("view"), a.Epoch())
	if err != nil {
		t.Fatal(err)
	}
	defer r.ReleaseDesktop()
	if _, err := NewGate(Policy{}).Admit(ctx, p, r); !errors.Is(err, ErrDenied) {
		t.Fatal("default allow")
	}
	policy := allowPolicy()
	allowed := true
	policy.Relay = func(context.Context, Peer, OpenRequest) bool { return allowed }
	policy.Approve = func(context.Context, Peer, OpenRequest) bool { allowed = false; return true }
	if _, err := NewGate(policy).Admit(ctx, p, r); !errors.Is(err, ErrDenied) {
		t.Fatal("approval overrode relay revocation")
	}
	policy.Approve = allow
	allowed = true
	g := NewGate(policy)
	v, err := g.Admit(ctx, p, r)
	if err != nil || v.ID() == "" || g.Recheck(ctx, v) != nil {
		t.Fatal("valid grant denied")
	}
	if NewGate(policy).Recheck(ctx, v) == nil || g.Recheck(ctx, VerifiedGrant{}) == nil {
		t.Fatal("unknown grant recognized")
	}
	allowed = false
	if g.Recheck(ctx, v) == nil {
		t.Fatal("device check skipped")
	}
	g.Revoke(v.ID())
	allowed = true
	if g.Recheck(ctx, v) == nil {
		t.Fatal("revoked grant resurrected")
	}
	select {
	case <-v.g.ctx.Done():
	default:
		t.Fatal("grant still active")
	}
	if _, err := g.Admit(ctx, p, r); !errors.Is(err, ErrDenied) {
		t.Fatal("one local decision minted multiple grants")
	}
	r, err = a.BindDesktop(ctx, p, desktopRequest("view"), a.Epoch())
	if err != nil {
		t.Fatal(err)
	}
	defer r.ReleaseDesktop()
	session, cancel := context.WithCancel(ctx)
	v, err = g.Admit(session, p, r)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	if g.Recheck(ctx, v) == nil {
		t.Fatal("expired session")
	}
	r.Deadline = time.Now().Add(2 * time.Minute)
	if _, err := g.Admit(ctx, p, r); err == nil {
		t.Fatal("unbounded grant")
	}
}

func TestTunnelLocalForwardContract(t *testing.T) {
	dst := Destination{Host: "db.example", Port: 443, IP: netip.MustParseAddr("192.0.2.10")}
	f := Forward{Mode: "-L", Network: "tcp", Bind: netip.MustParseAddrPort("127.0.0.1:8443"), Target: dst}
	policy := TunnelPolicy{Allow: []Destination{dst}}
	if _, err := (TunnelPolicy{}).Validate(f); err == nil {
		t.Fatal("empty allowlist opened destination")
	}
	for _, bind := range []string{"127.0.0.1:8443", "[::1]:8443"} {
		f.Bind = netip.MustParseAddrPort(bind)
		got, err := policy.Validate(f)
		if err != nil || got != netip.AddrPortFrom(dst.IP, dst.Port) {
			t.Fatal("expected numeric approved endpoint")
		}
	}
	for name, mutate := range map[string]func(*Forward){
		"wildcard":    func(f *Forward) { f.Bind = netip.MustParseAddrPort("0.0.0.0:9000") },
		"wildcard-v6": func(f *Forward) { f.Bind = netip.MustParseAddrPort("[::]:9000") },
		"lan":         func(f *Forward) { f.Bind = netip.MustParseAddrPort("192.168.0.1:9000") },
		"public":      func(f *Forward) { f.Bind = netip.MustParseAddrPort("203.0.113.1:9000") },
		"reverse":     func(f *Forward) { f.Mode = "-R" },
		"dynamic":     func(f *Forward) { f.Mode = "-D" },
		"udp":         func(f *Forward) { f.Network = "udp" },
		"port-change": func(f *Forward) { f.Target.Port++ },
		"dns-rebind":  func(f *Forward) { f.Target.IP = netip.MustParseAddr("127.0.0.1") },
		"alias":       func(f *Forward) { f.Target.Host = "other.example" },
		"invalid":     func(f *Forward) { f.Target.IP = netip.Addr{} },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := f
			mutate(&invalid)
			if _, err := policy.Validate(invalid); !errors.Is(err, ErrDenied) {
				t.Fatal("invalid forward accepted")
			}
		})
	}
	r := openRequest()
	r.Plugin, r.Method, r.Forward, r.Resource = "tunnel", "connect", f, "192.0.2.10:443"
	p := allowPolicy()
	if _, err := NewGate(p).Admit(t.Context(), peerFixture(t), r); err == nil {
		t.Fatal("generic policy bypassed allowlist")
	}
	p.Tunnel = policy
	g := NewGate(p)
	v, err := g.Admit(t.Context(), peerFixture(t), r)
	if err != nil || r.Capability() != NetworkConnect {
		t.Fatal("explicit network.connect denied")
	}
	g.Revoke(v.ID())
	r.Resource = "other:80"
	if _, err := g.Admit(t.Context(), peerFixture(t), r); err == nil {
		t.Fatal("pinned endpoint mismatch")
	}
}

func TestGateBoundsApprovalAndRecheck(t *testing.T) {
	p := allowPolicy()
	p.Approve = func(ctx context.Context, _ Peer, _ OpenRequest) bool {
		<-ctx.Done()
		return true
	}
	r := openRequest()
	r.Plugin, r.Method = "opencu", "discover"
	r.Deadline = time.Now().Add(25 * time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, err := NewGate(p).Admit(ctx, peerFixture(t), r); !errors.Is(err, ErrDenied) || ctx.Err() != nil {
		t.Fatal("late approval admitted or request deadline ignored")
	}
	p = allowPolicy()
	p.Device = func(_ context.Context, _ Peer, _ OpenRequest) bool { return true }
	g := NewGate(p)
	r.Deadline = time.Now().Add(10 * time.Second)
	v, err := g.Admit(ctx, peerFixture(t), r)
	if err != nil {
		t.Fatal(err)
	}
	g.Revoke(v.ID())
	if err := g.Recheck(ctx, v); !errors.Is(err, ErrDenied) {
		t.Fatal("revoked grant remained usable")
	}
}
