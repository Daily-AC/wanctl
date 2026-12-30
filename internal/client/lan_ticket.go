package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"wanctl/internal/admission"
	"wanctl/internal/config"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
)

func lanRetryAfter(value string, now time.Time) time.Duration {
	value = strings.Trim(value, " \t")
	if value != "" && strings.Trim(value, "0123456789") == "" {
		// An arbitrarily long sequence of digits is a valid delay. Clamp
		// before multiplication so neither parsing nor time.Duration wraps.
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds >= 60 {
			return time.Minute
		}
		if seconds > 0 {
			return time.Duration(seconds) * time.Second
		}
	} else if until, err := http.ParseTime(value); err == nil && until.After(now) {
		return min(until.Sub(now), time.Minute)
	}
	return protocol.LANTicketDeviceCooldown
}

func lanTicketError(ctx context.Context, err error) string {
	switch {
	case errors.Is(context.Cause(ctx), errLANRaceDeadline):
		return metrics.LANFallbackTimeout200ms
	case errors.Is(err, context.DeadlineExceeded), errors.Is(ctx.Err(), context.DeadlineExceeded):
		return metrics.LANTicketTimeout
	case errors.Is(err, context.Canceled), ctx.Err() != nil:
		return metrics.LANCanceled
	default:
		return metrics.LANTicketIO
	}
}

// Only an explicit agent response can indicate an open denial. Never forward
// arbitrary relay strings, response bodies or transport errors to metrics.
func mapRelayLANReason(reason string) string {
	switch reason {
	case metrics.LANFallbackDisabled, metrics.LANFallbackNoCandidate,
		metrics.LANFallbackTimeout200ms, metrics.LANFallbackNotOwnDevice,
		metrics.LANFallbackHandshakeErr, metrics.LANReadyTimeout:
		return reason
	case metrics.LANFallbackTicketRejected:
		return metrics.LANOpenDenied
	default:
		return metrics.LANTicketInvalid
	}
}

func (c *Client) requestLANTicket(ctx context.Context, dialURL, canonical string) (protocol.LANTicketResponse, string) {
	var empty protocol.LANTicketResponse
	base, err := config.RelayHTTPOrigin(dialURL)
	if err != nil {
		return empty, metrics.LANTicketInvalid
	}
	body, err := json.Marshal(protocol.LANTicketRequest{Target: canonical})
	if err != nil {
		return empty, metrics.LANTicketInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, protocol.LANNegotiationTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/lan/ticket", bytes.NewReader(body))
	if err != nil {
		return empty, metrics.LANTicketInvalid
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(protocol.LANNegotiationHeader, "1")
	admission.SetBearer(req, c.token)
	if ctx.Err() != nil {
		return empty, lanTicketError(ctx, ctx.Err())
	}
	cooldown := config.NewLANCooldown(base, canonical, c.tokenDigest())
	if ok, err := cooldown.Reserve(time.Now()); err != nil {
		return empty, metrics.LANCooldownIO
	} else if !ok {
		return empty, metrics.LANCooldown
	}
	resp, err := c.httpc.Do(req)
	if err != nil {
		return empty, lanTicketError(ctx, err)
	}
	defer resp.Body.Close()
	const maxTicketBytes = 16 << 10
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		now := time.Now()
		cooldown.Backoff(now, lanRetryAfter(resp.Header.Get("Retry-After"), now), resp.Header.Get(protocol.LANRateScopeHeader) == "namespace")
		return empty, metrics.LANTicketRateLimited
	case http.StatusUnauthorized:
		return empty, metrics.LANTicketUnauthorized
	case http.StatusForbidden:
		// Older relays identify owner-only routing by a fixed 403 message.
		raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTicketBytes+1))
		if err == nil && len(raw) <= maxTicketBytes {
			lower := strings.ToLower(string(raw))
			if strings.Contains(lower, "own device") || strings.Contains(lower, "non-delegated") {
				return empty, metrics.LANFallbackNotOwnDevice
			}
		}
		return empty, metrics.LANTicketForbidden
	case http.StatusNotFound:
		return empty, metrics.LANTicketOffline
	case http.StatusBadGateway:
		return empty, metrics.LANTicketUnreachable
	case http.StatusServiceUnavailable:
		return empty, metrics.LANTicketBusy
	case http.StatusOK:
	default:
		return empty, metrics.LANTicketHTTP
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTicketBytes+1))
	if err != nil {
		return empty, lanTicketError(ctx, err)
	}
	var ticket protocol.LANTicketResponse
	if len(raw) > maxTicketBytes || json.Unmarshal(raw, &ticket) != nil {
		return empty, metrics.LANTicketInvalid
	}
	if ticket.Reason != "" {
		return empty, mapRelayLANReason(ticket.Reason)
	}
	if ticket.Ticket == "" || len(ticket.Addrs) == 0 {
		return empty, metrics.LANEmptyOffer
	}
	return ticket, ""
}
