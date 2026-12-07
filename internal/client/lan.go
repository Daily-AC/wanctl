package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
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

type lanAttemptResult struct {
	conn   *tls.Conn
	timing dialTiming
	reason string
}

func isLANDialTimeout(dialCtx context.Context, err error) bool {
	return errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(dialCtx.Err(), context.DeadlineExceeded)
}

func mapRelayLANReason(reason string) string {
	switch reason {
	case metrics.LANFallbackDisabled:
		return metrics.LANFallbackDisabled
	case metrics.LANFallbackNoCandidate:
		return metrics.LANFallbackNoCandidate
	case metrics.LANFallbackTimeout200ms:
		return metrics.LANFallbackTimeout200ms
	case metrics.LANFallbackNotOwnDevice:
		return metrics.LANFallbackNotOwnDevice
	case metrics.LANFallbackTicketRejected:
		return metrics.LANFallbackTicketRejected
	case metrics.LANFallbackHandshakeErr:
		return metrics.LANFallbackHandshakeErr
	default:
		return metrics.LANFallbackTicketRejected
	}
}

func (c *Client) tryLANDirect(ctx context.Context, dialURL, canonical string, pinned transport.Peer, subnets []netip.Prefix) lanAttemptResult {
	start := time.Now()
	base, err := config.RelayHTTPOrigin(dialURL)
	if err != nil {
		return lanAttemptResult{reason: metrics.LANFallbackHandshakeErr}
	}
	reqBody, err := json.Marshal(protocol.LANTicketRequest{Target: canonical})
	if err != nil {
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/lan/ticket", bytes.NewReader(reqBody))
	if err != nil {
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}
	req.Header.Set("Content-Type", "application/json")
	admission.SetBearer(req, c.token)
	resp, err := c.httpc.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return lanAttemptResult{reason: metrics.LANFallbackTimeout200ms}
		}
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		lower := strings.ToLower(string(rawBody))
		if strings.Contains(lower, "own device") || strings.Contains(lower, "non-delegated") {
			return lanAttemptResult{reason: metrics.LANFallbackNotOwnDevice}
		}
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}
	if resp.StatusCode != http.StatusOK {
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}

	var ticketResp protocol.LANTicketResponse
	if err := json.Unmarshal(rawBody, &ticketResp); err != nil {
		return lanAttemptResult{reason: metrics.LANFallbackTicketRejected}
	}
	if ticketResp.Reason != "" {
		return lanAttemptResult{reason: mapRelayLANReason(ticketResp.Reason)}
	}
	if ticketResp.Ticket == "" || len(ticketResp.Addrs) == 0 {
		return lanAttemptResult{reason: metrics.LANFallbackNoCandidate}
	}
	candidates := transport.FilterSameSubnetCandidates(ticketResp.Addrs, subnets)
	if len(candidates) == 0 {
		return lanAttemptResult{reason: metrics.LANFallbackNoCandidate}
	}

	dialCtx, dialCancel := context.WithCancel(ctx)
	defer dialCancel()

	type candOutcome struct {
		conn   *tls.Conn
		tlsMS  int64
		reason string
	}
	ch := make(chan candOutcome, len(candidates))
	var wg sync.WaitGroup
	for _, addr := range candidates {
		wg.Add(1)
		go func(a string) {
			defer wg.Done()
			raw, err := c.dialLAN(dialCtx, a)
			if err != nil {
				ch <- candOutcome{reason: metrics.LANFallbackTimeout200ms}
				return
			}
			tlsStart := time.Now()
			dr, err := transport.ClientHandshake(dialCtx, raw, canonical, c.id, c.known)
			tlsMS := time.Since(tlsStart).Milliseconds()
			if err != nil {
				_ = raw.Close()
				why := metrics.LANFallbackHandshakeErr
				if isLANDialTimeout(dialCtx, err) {
					why = metrics.LANFallbackTimeout200ms
				}
				ch <- candOutcome{reason: why}
				return
			}
			if dr.FirstSeen || dr.PeerFP != pinned.Fingerprint {
				_ = dr.Conn.Close()
				ch <- candOutcome{reason: metrics.LANFallbackHandshakeErr}
				return
			}
			stopClose := context.AfterFunc(dialCtx, func() { _ = dr.Conn.Close() })
			if dl, ok := dialCtx.Deadline(); ok {
				_ = dr.Conn.SetDeadline(dl)
			} else {
				_ = dr.Conn.SetDeadline(time.Now().Add(protocol.LANRaceTimeout))
			}
			if err := protocol.WriteMessage(dr.Conn, protocol.Message{
				Kind:      protocol.KindLANTicket,
				LANTicket: ticketResp.Ticket,
			}); err != nil {
				stopClose()
				_ = dr.Conn.Close()
				why := metrics.LANFallbackTicketRejected
				if isLANDialTimeout(dialCtx, err) {
					why = metrics.LANFallbackTimeout200ms
				}
				ch <- candOutcome{reason: why}
				return
			}
			reply, err := protocol.ReadMessage(dr.Conn)
			if err != nil || reply.Kind != protocol.KindOK {
				stopClose()
				_ = dr.Conn.Close()
				why := metrics.LANFallbackTicketRejected
				if err != nil && isLANDialTimeout(dialCtx, err) {
					why = metrics.LANFallbackTimeout200ms
				}
				ch <- candOutcome{reason: why}
				return
			}
			if !stopClose() {
				_ = dr.Conn.Close()
				ch <- candOutcome{reason: metrics.LANFallbackTimeout200ms}
				return
			}
			_ = dr.Conn.SetDeadline(time.Time{})
			ch <- candOutcome{conn: dr.Conn, tlsMS: tlsMS}
		}(addr)
	}
	go func() {
		wg.Wait()
		close(ch)
	}()

	var (
		winner   *tls.Conn
		winTLSMS int64
		lastWhy  = metrics.LANFallbackTimeout200ms
	)
	for out := range ch {
		if out.conn != nil && winner == nil {
			winner = out.conn
			winTLSMS = out.tlsMS
			dialCancel()
		} else if out.conn != nil {
			_ = out.conn.Close()
		} else if out.reason != "" {
			lastWhy = out.reason
		}
	}
	if winner != nil {
		return lanAttemptResult{
			conn: winner,
			timing: dialTiming{
				dialMS:       time.Since(start).Milliseconds(),
				tlsMS:        winTLSMS,
				proxyUsed:    false,
				path:         metrics.PathLAN,
				dialRelayURL: dialURL,
			},
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		lastWhy = metrics.LANFallbackTimeout200ms
	}
	return lanAttemptResult{reason: lastWhy}
}

func (c *Client) raceRelayAndLAN(
	ctx context.Context,
	dialURL, canonical string,
	resolveMS int64,
	relayDialFn func() (net.Conn, int64, error),
) (net.Conn, error) {
	if lanSkipped(ctx) {
		ncRelay, dialMS, err := relayDialFn()
		if err != nil {
			return nil, err
		}
		return &timedConn{
			Conn: ncRelay,
			timing: dialTiming{
				dialMS:       dialMS,
				resolveMS:    resolveMS,
				proxyUsed:    config.ProxyActiveFor(dialURL),
				path:         c.telemetryPath(),
				dialRelayURL: dialURL,
			},
		}, nil
	}
	pinned, subnets, skipReason, eligible := c.canTryLANDirect(canonical)
	if !eligible {
		if skipReason != "" {
			c.RecordRouting(metrics.RoutingEvent{
				RelayID:           c.currentNodeID(),
				LANAttempted:      false,
				LANOK:             false,
				LANFallbackReason: skipReason,
			})
		}
		ncRelay, dialMS, err := relayDialFn()
		if err != nil {
			return nil, err
		}
		return &timedConn{
			Conn: ncRelay,
			timing: dialTiming{
				dialMS:       dialMS,
				resolveMS:    resolveMS,
				proxyUsed:    config.ProxyActiveFor(dialURL),
				path:         c.telemetryPath(),
				dialRelayURL: dialURL,
			},
		}, nil
	}

	lanStart := time.Now()
	lanCtx, lanCancel := context.WithTimeout(ctx, protocol.LANRaceTimeout)
	defer lanCancel()

	lanCh := make(chan lanAttemptResult, 1)
	go func() {
		lanCh <- c.tryLANDirect(lanCtx, dialURL, canonical, pinned, subnets)
	}()

	ncRelay, relayDialMS, relayErr := relayDialFn()
	if relayErr != nil {
		lanCancel()
		if res := <-lanCh; res.conn != nil {
			_ = res.conn.Close()
		}
		return nil, relayErr
	}

	var lanRes lanAttemptResult
	select {
	case lanRes = <-lanCh:
	case <-lanCtx.Done():
		lanCancel()
		lanRes = <-lanCh
	}
	probeMS := time.Since(lanStart).Milliseconds()
	if lanRes.conn != nil {
		_ = ncRelay.Close()
		c.RecordRouting(metrics.RoutingEvent{
			RelayID:      c.currentNodeID(),
			LANAttempted: true,
			LANOK:        true,
			LANProbeMS:   probeMS,
		})
		timing := lanRes.timing
		timing.resolveMS = resolveMS
		return &timedConn{
			Conn:         lanRes.conn,
			timing:       timing,
			preAuthedTLS: lanRes.conn,
		}, nil
	}
	reason := lanRes.reason
	if reason == "" {
		reason = metrics.LANFallbackTimeout200ms
	}
	c.RecordRouting(metrics.RoutingEvent{
		RelayID:           c.currentNodeID(),
		LANAttempted:      true,
		LANOK:             false,
		LANFallbackReason: reason,
		LANProbeMS:        probeMS,
	})
	return &timedConn{
		Conn: ncRelay,
		timing: dialTiming{
			dialMS:       relayDialMS,
			resolveMS:    resolveMS,
			proxyUsed:    config.ProxyActiveFor(dialURL),
			path:         c.telemetryPath(),
			dialRelayURL: dialURL,
		},
	}, nil
}
