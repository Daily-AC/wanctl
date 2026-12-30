package client

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"os"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/httpconn"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
	"wanctl/internal/transport"
)

// SetLANDirect overrides whether this Client may attempt on-demand LAN direct
// upgrades (used to disable LAN direct on delegated/MCP/portal callers).
func (c *Client) SetLANDirect(enabled bool) { c.lanDirect = enabled }

type skipLANContextKey struct{}

func withSkipLANDirect(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipLANContextKey{}, true)
}

func lanSkipped(ctx context.Context) bool {
	v, _ := ctx.Value(skipLANContextKey{}).(bool)
	return v
}

func (c *Client) lanDirectEnabled() bool {
	return c.lanDirect && config.LANDirectEnabled()
}

func (c *Client) currentNodeID() string {
	c.nodeMu.Lock()
	id := c.selectedNodeID
	c.nodeMu.Unlock()
	if id == "" {
		return protocol.DefaultNodeID
	}
	return id
}

func (c *Client) localLANSubnets() []netip.Prefix {
	if c.lanSubnetsFn != nil {
		return c.lanSubnetsFn()
	}
	return transport.LocalPrivateLANSubnets()
}

func (c *Client) dialLAN(ctx context.Context, addr string) (net.Conn, error) {
	if c.lanDialFn != nil {
		return c.lanDialFn(ctx, addr)
	}
	return transport.DialLAN(ctx, addr)
}

func (c *Client) canTryLANDirect(canonical string) (pinned transport.Peer, subnets []netip.Prefix, skipReason string, eligible bool) {
	if !c.lanDirect {
		return transport.Peer{}, nil, "", false
	}
	if !config.LANDirectEnabled() {
		return transport.Peer{}, nil, metrics.LANFallbackDisabled, false
	}
	if c.known == nil || canonical == "" {
		return transport.Peer{}, nil, "", false
	}
	pinned, ok := c.known.GetByName(canonical)
	if !ok || pinned.Fingerprint == "" {
		// Unpinned first-contact devices must pair/pin over relay first (no TOFU on LAN).
		return transport.Peer{}, nil, "", false
	}
	if owner, _, ok := splitOwnerDevice(canonical); ok && c.pool != nil {
		if info, hit := c.pool.getPeerInfo(c.peerKey()); hit && info.Namespace != "" && owner != info.Namespace {
			return transport.Peer{}, nil, metrics.LANFallbackNotOwnDevice, false
		}
	}
	subnets = c.localLANSubnets()
	if len(subnets) == 0 {
		return transport.Peer{}, nil, metrics.LANFallbackNoCandidate, false
	}
	return pinned, subnets, "", true
}

var errLANRaceDeadline = errors.New("LAN race deadline")

type lanAttemptResult struct {
	conn      *tls.Conn
	timing    dialTiming
	reason    string
	attempted bool
	probeMS   int64
	detail    metrics.LANDetail
}

type lanStage int

const (
	lanTCP lanStage = iota
	lanTLS
	lanAck
)

type lanCandidateResult struct {
	conn   *tls.Conn
	tlsMS  int64
	stage  lanStage
	reason string
	index  int
}

func lanDialFailure(ctx context.Context, err error, fallback string) string {
	if errors.Is(context.Cause(ctx), errLANRaceDeadline) || errors.Is(err, os.ErrDeadlineExceeded) {
		return metrics.LANFallbackTimeout200ms
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) {
		return metrics.LANCanceled
	}
	return fallback
}

func (c *Client) dialLANCandidate(ctx context.Context, addr, canonical, ticket string, pinned transport.Peer) (out lanCandidateResult) {
	raw, err := c.dialLAN(ctx, addr)
	if err != nil {
		var sysErr *os.SyscallError
		switch {
		case errors.Is(err, transport.ErrLANBind), lanBindAddressError(err),
			errors.As(err, &sysErr) && sysErr.Syscall == "bind":
			out.reason = metrics.LANBindFailed
		case lanRefused(err):
			out.reason = metrics.LANTCPRefused
		default:
			out.reason = lanDialFailure(ctx, err, metrics.LANTCPError)
		}
		return out
	}
	// Closing the raw socket also interrupts an in-flight TLS write or ACK
	// read without waiting for a TLS close notification on a stalled peer.
	stopClose := context.AfterFunc(ctx, func() { _ = raw.Close() })
	defer func() {
		if out.conn == nil {
			stopClose()
			_ = raw.Close()
		}
	}()
	out.stage = lanTLS
	start := time.Now()
	dr, err := transport.ClientHandshake(ctx, raw, canonical, c.id, c.known)
	out.tlsMS = time.Since(start).Milliseconds()
	if err != nil {
		out.reason = lanDialFailure(ctx, err, metrics.LANFallbackHandshakeErr)
		return out
	}
	if dr.FirstSeen || dr.PeerFP != pinned.Fingerprint {
		out.reason = metrics.LANFallbackHandshakeErr
		return out
	}
	out.stage = lanAck
	if err := protocol.WriteMessage(dr.Conn, protocol.Message{Kind: protocol.KindLANTicket, LANTicket: ticket}); err != nil {
		out.reason = lanDialFailure(ctx, err, metrics.LANTicketWriteFailed)
		return out
	}
	reply, err := protocol.ReadMessage(dr.Conn)
	if err != nil || reply.Kind != protocol.KindOK {
		out.reason = lanDialFailure(ctx, err, metrics.LANTicketAckLost)
		return out
	}
	if !stopClose() || ctx.Err() != nil {
		out.reason = lanDialFailure(ctx, ctx.Err(), metrics.LANCanceled)
		return out
	}
	out.conn = dr.Conn
	return out
}

func (c *Client) tryLANDirect(ctx context.Context, dialURL, canonical string, pinned transport.Peer, subnets []netip.Prefix) (res lanAttemptResult) {
	start := time.Now()
	ticket, reason := c.requestLANTicket(ctx, dialURL, canonical)
	if reason == metrics.LANCooldown || reason == metrics.LANCooldownIO {
		res.reason = reason
		return res
	}
	res.attempted = true
	res.detail.TicketMS = time.Since(start).Milliseconds()
	res.probeMS = res.detail.TicketMS
	if reason != "" {
		res.reason = reason
		return res
	}
	candidates := transport.FilterSameSubnetCandidates(ticket.Addrs, subnets)
	if len(candidates) == 0 {
		res.reason = metrics.LANNoOverlap
		return res
	}
	if ctx.Err() != nil {
		res.reason = lanDialFailure(ctx, ctx.Err(), metrics.LANCanceled)
		return res
	}

	directStart := time.Now()
	dialCtx, cancel := context.WithTimeoutCause(ctx, protocol.LANRaceTimeout, errLANRaceDeadline)
	defer cancel()
	results := make(chan lanCandidateResult, len(candidates))
	res.detail.DialAttempts = len(candidates)
	for i, addr := range candidates {
		go func() {
			out := c.dialLANCandidate(dialCtx, addr, canonical, ticket.Ticket, pinned)
			out.index = i
			results <- out
		}()
	}
	var best lanCandidateResult
	for range candidates {
		out := <-results
		if out.conn != nil {
			if res.conn != nil {
				_ = out.conn.NetConn().Close()
				continue
			}
			res.conn = out.conn
			res.detail.AckOK = true
			res.detail.DirectMS = time.Since(directStart).Milliseconds()
			res.probeMS = time.Since(start).Milliseconds()
			res.timing = dialTiming{dialMS: res.probeMS, tlsMS: out.tlsMS, path: metrics.PathLAN, dialRelayURL: dialURL}
			cancel()
			continue
		}
		if res.conn != nil && out.reason == metrics.LANCanceled {
			continue
		}
		switch out.stage {
		case lanTCP:
			res.detail.TCPFailures++
		case lanTLS:
			res.detail.TLSFailures++
		case lanAck:
			res.detail.AckFailures++
		}
		// Prefer the furthest completed stage, then the original offer order.
		// Completion order varies between goroutines and must not choose the reason.
		if best.reason == "" || out.stage > best.stage || (out.stage == best.stage && out.index < best.index) {
			best = out
		}
	}
	if res.conn == nil {
		res.detail.DirectMS = time.Since(directStart).Milliseconds()
		res.probeMS = time.Since(start).Milliseconds()
		res.reason = best.reason
	}
	return res
}

func (c *Client) raceRelayAndLAN(
	ctx context.Context,
	dialURL, canonical, nodeID string,
	resolveMS int64,
	relayDialFn func() (net.Conn, int64, error),
) (net.Conn, error) {
	if nodeID == "" && sameRelayOrigin(dialURL, c.effectiveScopeRelay()) {
		nodeID = c.currentNodeID()
	}
	if metrics.ValidateRelayID(nodeID) != nil {
		nodeID = protocol.DefaultNodeID
	}
	var lanCh chan lanAttemptResult
	var cancel context.CancelCauseFunc
	if !lanSkipped(ctx) {
		pinned, subnets, skipReason, eligible := c.canTryLANDirect(canonical)
		if eligible {
			var lanCtx context.Context
			lanCtx, cancel = context.WithCancelCause(ctx)
			defer cancel(nil)
			lanCh = make(chan lanAttemptResult, 1)
			go func() { lanCh <- c.tryLANDirect(lanCtx, dialURL, canonical, pinned, subnets) }()
		} else if skipReason != "" {
			c.RecordRouting(metrics.RoutingEvent{RelayID: nodeID, LANFallbackReason: skipReason})
		}
	}

	nc, relayMS, relayErr := relayDialFn()
	if lanCh != nil {
		// Admission on the relay remains mandatory. Allow negotiation to run
		// while it dials, but never hold a ready relay for more than 200 ms.
		var res lanAttemptResult
		if relayErr != nil {
			cancel(nil)
			res = <-lanCh
		} else {
			timer := time.AfterFunc(protocol.LANRaceTimeout, func() { cancel(errLANRaceDeadline) })
			res = <-lanCh
			timer.Stop()
		}

		res.detail.RelayFailed = relayErr != nil
		res.detail.Failure = res.reason
		if relayErr == nil && ctx.Err() != nil {
			relayErr = ctx.Err()
			res.detail.Failure = metrics.LANCanceled
		}
		if nc != nil && (res.conn != nil || relayErr != nil) {
			// Releasing an unused HTTP pre-dial can require a round trip.
			go httpconn.CloseUnused(nc)
		}
		if res.conn != nil && relayErr != nil {
			_ = res.conn.NetConn().Close()
		}
		c.RecordRouting(metrics.RoutingEvent{
			RelayID:           nodeID,
			LANAttempted:      res.attempted,
			LANOK:             res.conn != nil && relayErr == nil,
			LANFallbackReason: metrics.LegacyLANReason(res.reason),
			LANProbeMS:        res.probeMS,
			LANDetail:         &res.detail,
		})
		if res.conn != nil && relayErr == nil {
			res.timing.resolveMS = resolveMS
			return &timedConn{Conn: res.conn, timing: res.timing, preAuthedTLS: res.conn}, nil
		}
	}
	if relayErr != nil {
		return nil, relayErr
	}
	return &timedConn{
		Conn: nc,
		timing: dialTiming{
			dialMS:       relayMS,
			resolveMS:    resolveMS,
			proxyUsed:    config.ProxyActiveFor(dialURL),
			path:         c.telemetryPath(),
			dialRelayURL: dialURL,
		},
	}, nil
}
