package protocol

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

const NetworkConnect = "network.connect"

var ErrTunnelTarget = errors.New("expected an exact host:port with a canonical IP or lowercase DNS name and port 1-65535")

// ParseTunnelTarget accepts the same canonical spelling in local rules, CLI
// requests and stream resources. Never interpret globs, service names, IPv6
// zones, mapped IPv4 or abbreviated numeric addresses as DNS names.
func ParseTunnelTarget(raw string) (string, uint16, error) {
	host, port, err := net.SplitHostPort(raw)
	if err != nil || host == "" || len(host) > 253 {
		return "", 0, ErrTunnelTarget
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || net.JoinHostPort(host, strconv.FormatUint(n, 10)) != raw {
		return "", 0, ErrTunnelTarget
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !ValidTunnelIP(ip) || ip.String() != host {
			return "", 0, ErrTunnelTarget
		}
		return host, uint16(n), nil
	}
	letter := false
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", 0, ErrTunnelTarget
		}
		for _, c := range label {
			switch {
			case c >= 'a' && c <= 'z':
				letter = true
			case c >= '0' && c <= '9', c == '-':
			default:
				return "", 0, ErrTunnelTarget
			}
		}
	}
	if !letter {
		return "", 0, ErrTunnelTarget
	}
	return host, uint16(n), nil
}

func ValidTunnelIP(ip netip.Addr) bool {
	return ip.IsValid() && !ip.Is4In6() && ip.Zone() == "" && (ip.IsLoopback() || ip.IsGlobalUnicast())
}
