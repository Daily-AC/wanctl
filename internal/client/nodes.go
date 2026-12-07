package client

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wanctl/internal/config"
	"wanctl/internal/metrics"
	"wanctl/internal/protocol"
	"wanctl/internal/relayhttp"
	"wanctl/internal/relayprobe"
)

// EnableNodeRouting enables /nodes directory discovery and RTT-based automatic
// node selection (or explicit node pinning when pinNode != "auto").
func (c *Client) EnableNodeRouting(pinNode string) {
	pin := strings.ToLower(strings.TrimSpace(pinNode))
	if pin == "" {
		pin = config.DefaultRelayNode
	}
	c.nodeMu.Lock()
	c.nodeRouting = true
	c.relayNodePin = pin
	c.selectedNodeID = ""
	c.selectedRelayURL = ""
	c.lastNetSig = ""
	if c.prober == nil {
		c.prober = relayprobe.NewProber(relayprobe.Options{HTTPClient: c.nodeHTTPClient()})
	}
	c.nodeMu.Unlock()
}

// SelectedNode returns the currently selected relay node ID and URL.
func (c *Client) SelectedNode() (nodeID, relayURL string) {
	c.nodeMu.Lock()
	defer c.nodeMu.Unlock()
	return c.selectedNodeID, c.selectedRelayURL
}

func (c *Client) nodeHTTPClient() *http.Client {
	if c.httpc != nil {
		cp := *c.httpc
		if cp.Timeout == 0 || cp.Timeout > 5*time.Second {
			cp.Timeout = 5 * time.Second
		}
		return &cp
	}
	return &http.Client{Transport: relayhttp.Shared(), Timeout: 5 * time.Second}
}

func (c *Client) ensureProber() *relayprobe.Prober {
	c.nodeMu.Lock()
	defer c.nodeMu.Unlock()
	if c.prober == nil {
		c.prober = relayprobe.NewProber(relayprobe.Options{HTTPClient: c.nodeHTTPClient()})
	}
	return c.prober
}

// SelectRelayNode discovers /nodes and chooses the target relay node (probing
// RTTs when relay_node=auto). It returns the selected origin URL.
func (c *Client) SelectRelayNode(ctx context.Context, forceRefresh bool) (string, error) {
	c.nodeMu.Lock()
	enabled := c.nodeRouting
	pin := c.relayNodePin
	curURL := c.selectedRelayURL
	baseURL := c.relayURL
	c.nodeMu.Unlock()

	if !enabled || baseURL == "" {
		return baseURL, nil
	}

	prober := c.ensureProber()
	sel, err := prober.Select(ctx, relayprobe.SelectInput{
		BaseRelayURL: baseURL,
		Token:        c.token,
		PinNode:      pin,
		CurrentURL:   curURL,
		ForceRefresh: forceRefresh,
	})
	if err != nil {
		return "", err
	}

	netSig := relayprobe.NetworkSignature()
	c.nodeMu.Lock()
	prevURL := c.selectedRelayURL
	c.selectedNodeID = sel.NodeID
	c.selectedRelayURL = sel.NodeURL
	c.lastNetSig = netSig
	c.nodeMu.Unlock()

	if prevURL == "" || !sameRelayOrigin(prevURL, sel.NodeURL) {
		c.RecordRouting(metrics.RoutingEvent{
			RelayID:    sel.NodeID,
			ProbeRTTMS: sel.RTT.Milliseconds(),
		})
	}
	return sel.NodeURL, nil
}

func (c *Client) activeRelayURL(ctx context.Context) (string, error) {
	c.nodeMu.Lock()
	enabled := c.nodeRouting
	curURL := c.selectedRelayURL
	lastSig := c.lastNetSig
	pin := c.relayNodePin
	c.nodeMu.Unlock()

	if !enabled {
		return c.relayURL, nil
	}
	sig := relayprobe.NetworkSignature()
	if curURL != "" && sig == lastSig {
		return curURL, nil
	}
	force := curURL != "" && sig != lastSig
	selected, err := c.SelectRelayNode(ctx, force)
	if err != nil {
		// Explicit pin errors must surface rather than silently routing elsewhere.
		if pin != "" && pin != config.DefaultRelayNode {
			return "", err
		}
		if curURL != "" {
			return curURL, nil
		}
		return c.relayURL, nil
	}
	return selected, nil
}

func sameRelayOrigin(a, b string) bool {
	oa, ea := config.RelayHTTPOrigin(a)
	ob, eb := config.RelayHTTPOrigin(b)
	return ea == nil && eb == nil && oa == ob
}

func wsRelayURL(raw string) (string, error) {
	origin, err := config.RelayHTTPOrigin(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(origin)
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func normalizeNodeURL(raw, baseOrigin string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	origin, err := relayhttp.NodeOrigin(raw)
	if err != nil {
		return ""
	}
	if !relayhttp.AllowsNodeScheme(origin, baseOrigin) {
		return ""
	}
	return origin
}

type resolvedTarget struct {
	target       string
	legacyTarget string
	nodeID       string
	nodeURL      string
}

func (r resolvedTarget) dialRelay(fallback string) string {
	if r.nodeURL != "" {
		return r.nodeURL
	}
	return fallback
}

func isDeviceOfflineDialError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "dial relay (404)")
}

// Nodes fetches the node directory from the configured relay.
func (c *Client) Nodes(ctx context.Context) (protocol.NodeDirectory, error) {
	return c.ensureProber().FetchDirectory(ctx, c.relayURL, c.token)
}
