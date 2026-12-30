package pluginhost

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"wanctl/internal/sessionauth"
)

var ErrDenied = errors.New("extension_denied")

type Code string

const (
	Denied    Code = "denied"
	Cancelled Code = "cancelled"
	Revoked   Code = "revoked"
	Failed    Code = "failed"
)

type Stream interface {
	io.ReadWriteCloser
	Context() context.Context
	CloseWrite() error
	Reset(Code) error
}

type GrantID string

type Gate interface {
	Admit(context.Context, Peer, OpenRequest) (VerifiedGrant, error)
	Recheck(context.Context, VerifiedGrant) error
	Revoke(GrantID)
}

// Peer is constructed by the authenticated adapter, never from a wire frame.
// Only the dedicated controller connection is eligible (no portal, workspace,
// delegated or command-scoped sessions).
type Peer struct {
	namespace, device, session, fingerprint string
}

func (p Peer) Namespace() string   { return p.namespace }
func (p Peer) Device() string      { return p.device }
func (p Peer) Session() string     { return p.session }
func (p Peer) Fingerprint() string { return p.fingerprint }

func AuthenticatedPeer(auth sessionauth.Open, device, session, tlsFP, source string) (Peer, error) {
	if source != "controller" || auth.ExtensionSource != source || device == "" || tlsFP == "" || !auth.ValidFor(device) || session != auth.Session ||
		auth.CallerNamespace != auth.OwnerNamespace || auth.GrantID != "" || auth.CredentialID != "" || auth.ExecOnly != "" ||
		!auth.ExpiresAt.IsZero() || auth.ControllerFingerprint != "" && auth.ControllerFingerprint != tlsFP ||
		auth.Op != "" && auth.Op != "open" || auth.LANRequestID != "" || auth.LANTicket != "" || auth.LANReason != "" ||
		auth.Capabilities != sessionauth.FullCapabilities {
		return Peer{}, ErrDenied
	}
	return Peer{auth.OwnerNamespace, device, session, tlsFP}, nil
}

type OpenRequest struct {
	streamID  uint32          // assigned only by the receiving mux
	desktop   *desktopBinding // device-local proof, never accepted from the wire
	RequestID string
	Plugin    string
	Method    string
	Resource  string
	Forward   Forward
	Deadline  time.Time
}

func (r OpenRequest) Capability() string { return capability(r.Plugin, r.Method) }

// Policy checks the intersection of host, relay and device policy. Each check
// must affirm the specific capability. Approval alone never suffices.
type Check func(context.Context, Peer, OpenRequest) bool
type Policy struct {
	Host, Relay, Device, Approve Check
	Tunnel                       TunnelPolicy
}

type grant struct {
	id      GrantID
	peer    Peer
	request OpenRequest
	ctx     context.Context
	cancel  context.CancelFunc
	used    atomic.Bool
}

// VerifiedGrant is a short-lived, single-use reference. No grant fields,
// session credentials or peer identity are serialized to the plugin.
type VerifiedGrant struct{ g *grant }

func (v VerifiedGrant) ID() GrantID {
	if v.g == nil {
		return ""
	}
	return v.g.id
}

type policyGate struct {
	policy Policy
	mu     sync.Mutex
	active map[GrantID]*grant
}

func NewGate(p Policy) Gate {
	p.Tunnel.Allow = append([]Destination(nil), p.Tunnel.Allow...)
	return &policyGate{policy: p, active: make(map[GrantID]*grant)}
}

const maxGrant = time.Minute

func (p Policy) allows(ctx context.Context, peer Peer, r OpenRequest) bool {
	if ctx.Err() != nil || peer.fingerprint == "" || !validOpen(r.RequestID, r.Plugin, r.Method, r.Resource) || !time.Now().Before(r.Deadline) {
		return false
	}
	if (r.Plugin == "remote-desktop" || r.desktop != nil) && !r.DesktopAuthorized(peer) {
		return false
	}
	if r.Plugin == "tunnel" {
		target, err := p.Tunnel.Validate(r.Forward)
		if err != nil || target.String() != r.Resource {
			return false
		}
	} else if r.Forward != (Forward{}) {
		return false
	}
	for _, check := range []Check{p.Host, p.Relay, p.Device} {
		if check == nil || !check(ctx, peer, r) {
			return false
		}
	}
	return ctx.Err() == nil && time.Now().Before(r.Deadline)
}

func (g *policyGate) Admit(ctx context.Context, p Peer, r OpenRequest) (VerifiedGrant, error) {
	if time.Until(r.Deadline) > maxGrant || g.policy.Approve == nil {
		return VerifiedGrant{}, ErrDenied
	}
	if r.Capability() == NetworkConnect {
		// A rule issued after this grant cannot retroactively authorize it.
		r.Forward.admittedAt = time.Now()
	}
	lease, cancel := context.WithDeadline(ctx, r.Deadline)
	if !g.policy.allows(lease, p, r) || !g.policy.Approve(lease, p, r) || !g.policy.allows(lease, p, r) {
		cancel()
		return VerifiedGrant{}, ErrDenied
	}
	if r.desktop != nil && !r.desktop.admitted.CompareAndSwap(false, true) {
		cancel()
		return VerifiedGrant{}, ErrDenied
	}
	v := &grant{id: GrantID(rand.Text()), peer: p, request: r, ctx: lease, cancel: cancel}
	g.mu.Lock()
	g.active[v.id] = v
	g.mu.Unlock()
	context.AfterFunc(lease, func() { g.Revoke(v.id) })
	return VerifiedGrant{v}, nil
}

func (g *policyGate) Recheck(ctx context.Context, v VerifiedGrant) error {
	if v.g == nil {
		return ErrDenied
	}
	g.mu.Lock()
	active := g.active[v.ID()] == v.g
	g.mu.Unlock()
	if !active || v.g.ctx.Err() != nil || ctx.Err() != nil {
		return ErrDenied
	}
	check, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(v.g.ctx, cancel)
	defer stop()
	if !g.policy.allows(check, v.g.peer, v.g.request) || v.g.ctx.Err() != nil {
		g.Revoke(v.ID())
		return ErrDenied
	}
	return nil
}

func (g *policyGate) Revoke(id GrantID) {
	g.mu.Lock()
	if v := g.active[id]; v != nil {
		delete(g.active, id)
		v.cancel()
	}
	g.mu.Unlock()
}
