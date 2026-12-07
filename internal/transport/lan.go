package transport

import (
	"context"
	"fmt"
	"net"
	"net/netip"

	"wanctl/internal/protocol"
)

var (
	rfc1918Net10  = netip.MustParsePrefix("10.0.0.0/8")
	rfc1918Net172 = netip.MustParsePrefix("172.16.0.0/12")
	rfc1918Net192 = netip.MustParsePrefix("192.168.0.0/16")
	cgnatNet      = netip.MustParsePrefix("100.64.0.0/10")
	ulaNet        = netip.MustParsePrefix("fc00::/7")
)

// IsAllowedLANIP reports whether addr is strictly an RFC 1918 IPv4 address or
// an RFC 4193 IPv6 ULA address (without zone). Loopback, link-local, CGNAT
// (100.64.0.0/10), multicast, unspecified, and public/global IPs are rejected.
func IsAllowedLANIP(addr netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsInterfaceLocalMulticast() || addr.IsUnspecified() {
		return false
	}
	if addr.Is4() {
		if cgnatNet.Contains(addr) {
			return false
		}
		return rfc1918Net10.Contains(addr) || rfc1918Net172.Contains(addr) || rfc1918Net192.Contains(addr)
	}
	return ulaNet.Contains(addr)
}

// ValidateLANCandidateAddr parses a host:port candidate and requires a valid
// literal private LAN IP (no hostnames, no zone, port > 0).
func ValidateLANCandidateAddr(raw string) (netip.AddrPort, bool) {
	ap, err := netip.ParseAddrPort(raw)
	if err != nil || !ap.IsValid() || ap.Port() == 0 {
		return netip.AddrPort{}, false
	}
	addr := ap.Addr()
	if addr.Zone() != "" {
		return netip.AddrPort{}, false
	}
	addr = addr.Unmap()
	if !IsAllowedLANIP(addr) {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(addr, ap.Port()), true
}

func interfaceEligibleForLAN(ifc net.Interface) bool {
	return ifc.Flags&net.FlagUp != 0 &&
		ifc.Flags&net.FlagLoopback == 0 &&
		ifc.Flags&net.FlagPointToPoint == 0
}

// LocalPrivateLANIPs returns deduplicated, bounded private LAN IP addresses on
// local up, non-loopback, non-point-to-point interfaces (IPv4 preferred first).
func LocalPrivateLANIPs() []netip.Addr {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	return privateLANIPsFrom(ifaces, func(ifc net.Interface) ([]net.Addr, error) {
		return ifc.Addrs()
	})
}

func privateLANIPsFrom(ifaces []net.Interface, getAddrs func(net.Interface) ([]net.Addr, error)) []netip.Addr {
	var v4, v6 []netip.Addr
	seen := map[netip.Addr]struct{}{}
	for _, ifc := range ifaces {
		if !interfaceEligibleForLAN(ifc) {
			continue
		}
		addrs, err := getAddrs(ifc)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !IsAllowedLANIP(addr) {
				continue
			}
			if _, dup := seen[addr]; dup {
				continue
			}
			seen[addr] = struct{}{}
			if addr.Is4() {
				v4 = append(v4, addr)
			} else {
				v6 = append(v6, addr)
			}
		}
	}
	combined := append(v4, v6...)
	if len(combined) > protocol.MaxLANCandidates {
		combined = combined[:protocol.MaxLANCandidates]
	}
	return combined
}

// LocalPrivateLANSubnets returns the directly-connected private LAN prefixes on
// local up, non-loopback, non-point-to-point interfaces.
func LocalPrivateLANSubnets() []netip.Prefix {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	return privateLANSubnetsFrom(ifaces, func(ifc net.Interface) ([]net.Addr, error) {
		return ifc.Addrs()
	})
}

func privateLANSubnetsFrom(ifaces []net.Interface, getAddrs func(net.Interface) ([]net.Addr, error)) []netip.Prefix {
	var out []netip.Prefix
	seen := map[netip.Prefix]struct{}{}
	for _, ifc := range ifaces {
		if !interfaceEligibleForLAN(ifc) {
			continue
		}
		addrs, err := getAddrs(ifc)
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			addr, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			addr = addr.Unmap()
			if !IsAllowedLANIP(addr) {
				continue
			}
			ones, bits := ipNet.Mask.Size()
			if bits == 0 || ones <= 0 || ones > bits {
				continue
			}
			if addr.Is4() && ones < 8 {
				continue
			}
			if addr.Is6() && ones < 7 {
				continue
			}
			pfx := netip.PrefixFrom(addr, ones).Masked()
			if !pfx.IsValid() {
				continue
			}
			if _, dup := seen[pfx]; dup {
				continue
			}
			seen[pfx] = struct{}{}
			out = append(out, pfx)
		}
	}
	return out
}

// FilterSameSubnetCandidates filters remote candidate addresses to those that
// are valid private LAN literals and belong to at least one local subnet.
func FilterSameSubnetCandidates(candidates []string, localSubnets []netip.Prefix) []string {
	if len(candidates) == 0 || len(localSubnets) == 0 {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, raw := range candidates {
		if len(out) >= protocol.MaxLANCandidates {
			break
		}
		ap, ok := ValidateLANCandidateAddr(raw)
		if !ok {
			continue
		}
		addr := ap.Addr()
		matched := false
		for _, pfx := range localSubnets {
			if pfx.Contains(addr) {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		norm := ap.String()
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return out
}

// ListenLAN binds ephemeral :0 TCP listeners on each allowed private LAN IP.
// Callers must close all returned listeners immediately after accepting at most
// one connection or on timeout.
func ListenLAN(ips []netip.Addr) ([]net.Listener, []string, error) {
	if len(ips) == 0 {
		return nil, nil, fmt.Errorf("no private LAN addresses available")
	}
	var listeners []net.Listener
	var addrs []string
	for _, ip := range ips {
		if len(listeners) >= protocol.MaxLANCandidates {
			break
		}
		ip = ip.Unmap()
		if !IsAllowedLANIP(ip) {
			continue
		}
		ln, err := net.Listen("tcp", netip.AddrPortFrom(ip, 0).String())
		if err != nil {
			continue
		}
		listeners = append(listeners, ln)
		addrs = append(addrs, ln.Addr().String())
	}
	if len(listeners) == 0 {
		return nil, nil, fmt.Errorf("failed to bind any ephemeral LAN listener")
	}
	return listeners, addrs, nil
}

// DialLAN dials a validated private LAN candidate address using BindControl to
// bypass TUN/VPN routing hijacks and a bounded 200ms dial timeout.
func DialLAN(ctx context.Context, addr string) (net.Conn, error) {
	ap, ok := ValidateLANCandidateAddr(addr)
	if !ok {
		return nil, fmt.Errorf("rejected non-LAN candidate address")
	}
	d := &net.Dialer{
		Timeout: protocol.LANRaceTimeout,
		Control: BindControl,
	}
	return d.DialContext(ctx, "tcp", ap.String())
}
