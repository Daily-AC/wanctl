package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"sync"
	"time"

	"wanctl/internal/eventlog"
	"wanctl/internal/pluginhost"
	"wanctl/internal/protocol"
	"wanctl/internal/sessionauth"
)

type extensionState struct {
	host    pluginhost.Host
	gate    pluginhost.Gate
	slots   chan struct{}
	desktop desktopExtensions
}

func (a *Agent) initExtensions() {
	// The built-in tunnel has no filesystem or installation path.
	g := pluginhost.NewGate(pluginhost.Policy{
		Host: func(ctx context.Context, _ pluginhost.Peer, r pluginhost.OpenRequest) bool {
			_, err := a.extensions.host.List(ctx)
			return err == nil && r.Capability() == pluginhost.NetworkConnect
		},
		Relay: func(_ context.Context, p pluginhost.Peer, _ pluginhost.OpenRequest) bool {
			// Only AuthenticatedPeer can construct this proof. The relay's
			// access lease owns both carrier legs through revocation and EOF.
			return p.Device() == a.DeviceID() && p.Namespace() != "" && p.Session() != ""
		},
		Device: func(_ context.Context, p pluginhost.Peer, _ pluginhost.OpenRequest) bool {
			return a.extensionTrusted(p.Fingerprint())
		},
		Approve: func(_ context.Context, _ pluginhost.Peer, r pluginhost.OpenRequest) bool {
			return a.engine.NetworkAllowed(r.Forward.Target.Requested(), r.Resource)
		},
		Tunnel: pluginhost.TunnelPolicy{Approved: func(d pluginhost.Destination, since time.Time) bool {
			return a.engine.NetworkAllowedSince(since, d.Requested(), d.Endpoint().String())
		}},
	})
	a.extensions = extensionState{
		host: pluginhost.NewTunnelHost(g), gate: g,
		slots: make(chan struct{}, pluginhost.MaxTunnelStreams),
	}
	a.initDesktopExtensions()
}

func (a *Agent) extensionTrusted(fp string) bool {
	return a.known != nil && a.known.CurrentlyTrusted("", fp) && a.portalAdmins != nil && a.portalAdmins.NonPortal(fp)
}

// extensionPeer checks the original relay open, which retains owner identity.
// A fresh extension never performs implicit pairing, even with --yes.
func (a *Agent) extensionPeer(ctx context.Context, auth sessionauth.Open, fp string) (pluginhost.Peer, error) {
	if a.extensions.host == nil {
		return pluginhost.Peer{}, pluginhost.ErrPrivilegedHostDisabled
	}
	if _, err := a.extensions.host.List(ctx); err != nil {
		return pluginhost.Peer{}, err
	}
	p, err := pluginhost.AuthenticatedPeer(auth, a.DeviceID(), auth.Session, fp, "controller")
	if err != nil || auth.URL != "" && auth.URL != "/session/"+auth.Session || !a.extensionTrusted(fp) {
		return pluginhost.Peer{}, pluginhost.ErrDenied
	}
	return p, nil
}

func (a *Agent) serveExtensions(ctx context.Context, conn *tls.Conn, auth sessionauth.Open, fp string, first []byte) {
	peer, err := a.extensionPeer(ctx, auth, fp)
	if err != nil {
		a.refuse(conn, fp, "", "rejected:capability", protocol.Message{Kind: protocol.KindReject, Reason: err.Error()}, auditSession(auth))
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux, err := pluginhost.AcceptMux(ctx, conn, first, peer)
	if err != nil {
		return
	}
	var wg sync.WaitGroup
	defer func() {
		cancel()
		mux.Close()
		wg.Wait()
	}()
	// Check idle channels too. Losing controller trust closes the listener,
	// while losing a destination rule only tears down its individual streams.
	wg.Go(func() {
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-mux.Done():
				cancel()
				return
			case <-tick.C:
				if !a.extensionTrusted(fp) {
					cancel()
					return
				}
			}
		}
	})
	for {
		req, stream, err := mux.Pending(ctx)
		if err != nil {
			return
		}
		select {
		case a.extensions.slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-a.extensions.slots }()
				a.openExtension(ctx, peer, req, stream)
			})
		default:
			_ = stream.Reset(pluginhost.Failed)
		}
	}
}

func (a *Agent) openExtension(ctx context.Context, p pluginhost.Peer, req pluginhost.OpenRequest, s pluginhost.Stream) {
	decision := "denied"
	exit := 1
	defer func() {
		a.logSessionEvent(sessionAudit{}, eventlog.Event{Type: "extension", PeerFP: p.Fingerprint(), Detail: req.Capability(), Decision: decision, Exit: &exit})
	}()
	if req.Plugin == "remote-desktop" {
		if err := a.openDesktop(p, req, s); err != nil {
			if errors.Is(err, pluginhost.ErrCooldown) {
				_ = s.Reset(pluginhost.PhysicalCooldown)
			} else if errors.Is(err, pluginhost.ErrDenied) || errors.Is(err, pluginhost.ErrBusy) {
				_ = s.Reset(pluginhost.Denied)
			} else {
				_ = s.Reset(pluginhost.Failed)
			}
			return
		}
		decision, exit = "approved once", 0
		return
	}
	if _, err := a.extensions.host.List(ctx); err != nil || req.Capability() != pluginhost.NetworkConnect ||
		!req.Forward.LocalTCP() || !a.extensionTrusted(p.Fingerprint()) {
		_ = s.Reset(pluginhost.Denied)
		return
	}
	dst, err := a.resolveTunnel(s.Context(), req.Resource, net.DefaultResolver.LookupNetIP)
	if err != nil {
		_ = s.Reset(pluginhost.Denied)
		return
	}
	req.Forward.Target = dst
	req.Resource = dst.Endpoint().String()
	grant, err := a.extensions.gate.Admit(ctx, p, req)
	if err != nil {
		_ = s.Reset(pluginhost.Denied)
		return
	}
	defer a.extensions.gate.Revoke(grant.ID())
	decision = "pre-approved"
	if err := a.extensions.host.Open(ctx, grant, s); err != nil {
		if errors.Is(err, pluginhost.ErrDenied) {
			decision = "denied"
			_ = s.Reset(pluginhost.Denied)
		} else {
			_ = s.Reset(pluginhost.Failed)
		}
		return
	}
	exit = 0
}

// Reject unapproved names before any DNS query. No controller-supplied IP,
// wildcard, search result or second resolution can replace the exact grant.
func (a *Agent) resolveTunnel(ctx context.Context, target string, lookup func(context.Context, string, string) ([]netip.Addr, error)) (pluginhost.Destination, error) {
	host, port, err := protocol.ParseTunnelTarget(target)
	if err != nil || ctx.Err() != nil || !a.engine.NetworkAllowed(target) {
		return pluginhost.Destination{}, pluginhost.ErrDenied
	}
	dst := pluginhost.Destination{Host: host, Port: port}
	if ip, err := netip.ParseAddr(host); err == nil {
		dst.IP = ip
		return dst, nil
	}
	resolve, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := lookup(resolve, "ip", host)
	if err == nil && resolve.Err() == nil && len(ips) <= 64 {
		for _, ip := range ips {
			dst.IP = ip.Unmap()
			if protocol.ValidTunnelIP(dst.IP) && a.engine.NetworkAllowed(target, dst.Endpoint().String()) {
				return dst, nil
			}
		}
	}
	return pluginhost.Destination{}, pluginhost.ErrDenied
}
