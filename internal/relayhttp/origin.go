package relayhttp

import (
	"fmt"
	"net/url"
	"strings"
)

// RelayHTTPOrigin converts a relay's dial URL to the HTTP(S) base used by
// peers, long-poll, enrollment, and other finite HTTP requests. Parse the
// scheme rather than replacing the first "ws" substring: a hostname such as
// relay.aws.example must remain unchanged.
func RelayHTTPOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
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
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return "", fmt.Errorf("invalid relay URL %q", raw)
	}
	return out, nil
}
