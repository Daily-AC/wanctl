package relay

import "wanctl/internal/relay/upstream"

// UpstreamTokenStore resolves tokens via another relay's admin API with TTL
// caching for non-delegated credentials.
type UpstreamTokenStore = upstream.Store

// NewUpstreamTokenStore builds a store resolving against upstreamURL with secret.
func NewUpstreamTokenStore(upstreamURL, secret string) *UpstreamTokenStore {
	return upstream.New(upstreamURL, secret)
}

// ChainTokenStore tries each store in order and returns the first hit.
type ChainTokenStore = upstream.Chain
