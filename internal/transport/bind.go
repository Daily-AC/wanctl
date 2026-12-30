package transport

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

// ErrLANBind distinguishes local interface binding failures from a failed TCP connect.
var ErrLANBind = errors.New("LAN interface bind failed")

// BindControl pins LAN dials to the physical interface owning the destination
// subnet (bypassing TUN/proxy default routes such as IP_BOUND_IF on macOS).
func BindControl(network, address string, c syscall.RawConn) error {
	if err := bindControl(network, address, c); err != nil {
		return fmt.Errorf("%w: %w", ErrLANBind, err)
	}
	return nil
}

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

// interfaceForIP returns the index of the up, non-loopback, non-point-to-point
// interface whose directly-connected subnet contains ip. TUN/VPN point-to-point
// interfaces and unrelated routes are excluded so physical LAN interfaces win.
func interfaceForIP(ip net.IP) (int, bool) {
	if ip == nil {
		return 0, false
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0, false
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagPointToPoint != 0 {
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
