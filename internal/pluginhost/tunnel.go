package pluginhost

import (
	"net/netip"
	"strings"
)

const NetworkConnect = "network.connect"

// Destination binds an exact requested hostname and port to one approved
// resolution. Multiple approved addresses require separate entries.
type Destination struct {
	Host string
	Port uint16
	IP   netip.Addr
}

type Forward struct {
	Mode    string
	Network string
	Bind    netip.AddrPort
	Target  Destination
}

type TunnelPolicy struct {
	Allow []Destination
}

// Validate accepts local TCP forwarding only. A dialer must use the returned
// numeric endpoint, never resolve the hostname a second time.
func (p TunnelPolicy) Validate(f Forward) (netip.AddrPort, error) {
	dst := f.Target
	ip := dst.IP
	if f.Mode != "-L" || f.Network != "tcp" || !f.Bind.IsValid() || !f.Bind.Addr().IsLoopback() ||
		f.Bind.Addr().Zone() != "" || f.Bind.Addr().Is4In6() || f.Bind.Port() == 0 ||
		!ip.IsValid() || ip.Is4In6() || ip.Zone() != "" || (!ip.IsLoopback() && !ip.IsGlobalUnicast()) ||
		dst.Port == 0 || !validHost(dst.Host, ip) {
		return netip.AddrPort{}, ErrDenied
	}
	for _, rule := range p.Allow {
		if rule == dst {
			return netip.AddrPortFrom(ip, dst.Port), nil
		}
	}
	return netip.AddrPort{}, ErrDenied
}

func validHost(host string, ip netip.Addr) bool {
	if literal, err := netip.ParseAddr(host); err == nil {
		return literal == ip && literal.String() == host
	}
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}
