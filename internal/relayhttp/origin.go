package relayhttp

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"
)

// RelayHTTPOrigin converts a relay's dial URL to the HTTP(S) base used by
// peers, long-poll, enrollment, and other finite HTTP requests. Parse the
// scheme rather than replacing the first "ws" substring: a hostname such as
// relay.aws.example must remain unchanged.
func RelayHTTPOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" {
		return "", fmt.Errorf("invalid relay URL %q", raw)
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	case "http", "https":
	default:
		return "", fmt.Errorf("unsupported relay URL scheme %q", u.Scheme)
	}
	u.RawQuery = ""
	u.Fragment = ""
	out := strings.TrimRight(u.String(), "/")
	parsed, err := url.Parse(out)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" || parsed.User != nil {
		return "", fmt.Errorf("invalid relay URL %q", raw)
	}
	return out, nil
}

// NodeOrigin validates and normalizes a relay node directory origin URL.
// Unlike RelayHTTPOrigin, node directory entries must be scheme+host[:port]
// origins with no sub-path, query string, or fragment.
func NodeOrigin(raw string) (string, error) {
	rawURL, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || rawURL.RawQuery != "" || rawURL.Fragment != "" {
		return "", fmt.Errorf("invalid node URL %q", raw)
	}
	origin, err := RelayHTTPOrigin(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("node URL %q must not contain a path", raw)
	}
	return origin, nil
}

// IsLoopbackHost reports whether host (without port) is localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(strings.Trim(h, "[]")); err == nil {
		return ip.IsLoopback()
	}
	if splitHost, _, err := net.SplitHostPort(h); err == nil {
		return IsLoopbackHost(splitHost)
	}
	return false
}

// AllowsNodeScheme enforces that an https/wss primary/base relay never accepts
// a non-loopback http:// node URL downgrade.
func AllowsNodeScheme(nodeOrigin, baseOrigin string) bool {
	base, err := url.Parse(strings.TrimSpace(baseOrigin))
	if err != nil {
		return true
	}
	node, err := url.Parse(strings.TrimSpace(nodeOrigin))
	if err != nil {
		return false
	}
	if (base.Scheme == "https" || base.Scheme == "wss") && node.Scheme == "http" {
		return IsLoopbackHost(node.Hostname())
	}
	return true
}
