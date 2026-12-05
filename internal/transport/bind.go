package transport

import (
	"net"
	"syscall"
)

// bindControl pins LAN dials to the physical interface owning the destination
// subnet (bypassing TUN/proxy default routes such as IP_BOUND_IF on macOS).
func bindControl(network, address string, c syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return nil
	}
	idx, ok := interfaceForIP(ip)
	if !ok {
		return nil
	}
	return bindSocketToIface(c, ip, idx)
}

// interfaceForIP returns the index of the up, non-loopback interface whose
// directly-connected subnet contains ip. A TUN with an unrelated /30 (like
// 198.18.0.0/30) is naturally excluded because it doesn't contain a LAN IP.
func interfaceForIP(ip net.IP) (int, bool) {
	if ip == nil {
		return 0, false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, false
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok && n.Contains(ip) {
				return ifc.Index, true
			}
		}
	}
	return 0, false
}
