package pluginhost

import (
	"net"
	"net/netip"
	"strconv"
	"time"

	"wanctl/internal/protocol"
)

const NetworkConnect = protocol.NetworkConnect

// Destination binds an exact requested hostname and port to one approved
// resolution. Multiple approved addresses require separate entries.
type Destination struct {
	Host string
	Port uint16
	IP   netip.Addr
}

func (d Destination) Requested() string {
	return net.JoinHostPort(d.Host, strconv.Itoa(int(d.Port)))
}

func (d Destination) Endpoint() netip.AddrPort {
	return netip.AddrPortFrom(d.IP, d.Port)
}

type Forward struct {
	admittedAt time.Time // stamped by the gate, never accepted from the wire
	Mode       string
	Network    string
	Bind       netip.AddrPort
	Target     Destination
}

func (f Forward) LocalTCP() bool {
	ip := f.Bind.Addr()
	return f.Mode == "-L" && f.Network == "tcp" && f.Bind.Port() != 0 && ip.IsLoopback() && !ip.Is4In6() && ip.Zone() == ""
}

type TunnelPolicy struct {
	Allow []Destination
	// Approved is the live device allowlist, for a host whose rules can
	// change while a stream is in flight.
	Approved func(Destination, time.Time) bool
}

// Validate accepts local TCP forwarding only. A dialer must use the returned
// numeric endpoint, never resolve the hostname a second time.
func (p TunnelPolicy) Validate(f Forward) (netip.AddrPort, error) {
	dst := f.Target
	if !f.LocalTCP() || !protocol.ValidTunnelIP(dst.IP) {
		return netip.AddrPort{}, ErrDenied
	}
	host, _, err := protocol.ParseTunnelTarget(dst.Requested())
	if err != nil || host != dst.Host {
		return netip.AddrPort{}, ErrDenied
	}
	if literal, err := netip.ParseAddr(host); err == nil && literal != dst.IP {
		return netip.AddrPort{}, ErrDenied
	}
	if p.Approved != nil {
		if !p.Approved(dst, f.admittedAt) {
			return netip.AddrPort{}, ErrDenied
		}
		if len(p.Allow) == 0 {
			return dst.Endpoint(), nil
		}
	}
	for _, rule := range p.Allow {
		if rule == dst {
			return dst.Endpoint(), nil
		}
	}
	return netip.AddrPort{}, ErrDenied
}
