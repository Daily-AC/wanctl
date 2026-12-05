// Package androiddns configures explicit nameservers for CGO_ENABLED=0 Android
// builds, where bionic/netd is unreachable and /etc/resolv.conf is absent.
// getprop net.dns1 is ignored because netd stopped publishing it after Android 8.
package androiddns

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"time"
)

// FallbackNameservers span independent operators (AliDNS first for CN relays).
var FallbackNameservers = []string{"223.5.5.5:53", "8.8.8.8:53", "1.1.1.1:53"}

// EnvVar overrides nameservers (comma-separated; bare addresses get :53).
const EnvVar = "WANCTL_DNS"

// Nameservers returns the resolver list in precedence order: WANCTL_DNS,
// /etc/resolv.conf (nil = keep stock Go resolver), $PREFIX/etc/resolv.conf
// (Termux), or FallbackNameservers.
func Nameservers(getenv func(string) string, readFile func(string) ([]byte, error)) []string {
	if v := strings.TrimSpace(getenv(EnvVar)); v != "" {
		if servers := parseList(v); len(servers) > 0 {
			return servers
		}
	}
	if _, err := readFile("/etc/resolv.conf"); err == nil {
		return nil
	}
	if prefix := strings.TrimSpace(getenv("PREFIX")); prefix != "" {
		if b, err := readFile(prefix + "/etc/resolv.conf"); err == nil {
			if servers := parseResolvConf(string(b)); len(servers) > 0 {
				return servers
			}
		}
	}
	return FallbackNameservers
}

// parseList splits a comma-separated WANCTL_DNS value into dial targets.
func parseList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if s := withPort(strings.TrimSpace(part)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// parseResolvConf extracts the nameserver lines from a resolv.conf body,
// ignoring comments and the options/search directives the Go resolver would
// otherwise apply — we only need somewhere to send the query.
func parseResolvConf(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if i := strings.IndexAny(line, "#;"); i >= 0 {
			line = line[:i]
		}
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		if s := withPort(fields[1]); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// withPort appends the DNS port to a bare address, leaving host:port and
// bracketed IPv6 literals alone.
func withPort(addr string) string {
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	if strings.Count(addr, ":") >= 2 && !strings.HasPrefix(addr, "[") {
		return "[" + addr + "]:53" // bare IPv6 literal
	}
	return addr + ":53"
}

// dialFunc matches net.Dialer.DialContext so tests can observe which server a
// query was actually sent to.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Resolver builds a pure-Go resolver that talks to the given servers.
func Resolver(servers []string) *net.Resolver {
	return resolverWith(servers, func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := net.Dialer{Timeout: 5 * time.Second}
		return d.DialContext(ctx, network, addr)
	})
}

// resolverWith is Resolver with an injectable dialer.
//
// Go's resolver calls Dial once per query attempt and retries on failure, so
// rotating the server on each call turns those built-in retries into real
// failover across operators rather than three tries at the same dead address.
func resolverWith(servers []string, dial dialFunc) *net.Resolver {
	if len(servers) == 0 {
		return nil
	}
	var next atomic.Uint64
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			server := servers[int((next.Add(1)-1)%uint64(len(servers)))]
			return dial(ctx, network, server)
		},
	}
}
