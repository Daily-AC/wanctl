package transport

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"testing"

	"wanctl/internal/protocol"
)

func TestIsAllowedLANIP(t *testing.T) {
	allowed := []string{
		"10.0.0.1",
		"10.255.255.254",
		"172.16.0.1",
		"172.31.255.254",
		"192.168.0.1",
		"192.168.1.50",
		"::ffff:192.168.1.10",
		"fc00::1",
		"fd12:3456:789a::1",
	}
	for _, s := range allowed {
		addr := netip.MustParseAddr(s)
		if !IsAllowedLANIP(addr) {
			t.Errorf("IsAllowedLANIP(%q) = false, want true", s)
		}
	}

	rejected := []string{
		"127.0.0.1",
		"127.0.1.1",
		"::1",
		"169.254.0.1",
		"169.254.169.254",
		"fe80::1",
		"fe80::1%en0",
		"fd00::1%eth0",
		"100.64.0.1",
		"100.100.100.100",
		"100.127.255.254",
		"224.0.0.1",
		"239.255.255.250",
		"ff02::1",
		"0.0.0.0",
		"::",
		"198.18.0.1",
		"198.19.255.254",
		"172.15.255.254",
		"172.32.0.1",
		"8.8.8.8",
		"1.1.1.1",
		"2001:4860:4860::8888",
	}
	for _, s := range rejected {
		addr := netip.MustParseAddr(s)
		if IsAllowedLANIP(addr) {
			t.Errorf("IsAllowedLANIP(%q) = true, want false", s)
		}
	}
	if IsAllowedLANIP(netip.Addr{}) {
		t.Error("IsAllowedLANIP(invalid) = true, want false")
	}
}

func TestValidateLANCandidateAddr(t *testing.T) {
	valid := []string{
		"192.168.1.10:8443",
		"10.1.2.3:1234",
		"172.16.5.6:443",
		"[fd00::1]:9000",
	}
	for _, s := range valid {
		if ap, ok := ValidateLANCandidateAddr(s); !ok || ap.Port() == 0 {
			t.Errorf("ValidateLANCandidateAddr(%q) = (%v, %v), want valid", s, ap, ok)
		}
	}

	invalid := []string{
		"",
		"localhost:8080",
		"192.168.1.10",
		"192.168.1.10:0",
		"127.0.0.1:8080",
		"[::1]:8080",
		"169.254.1.2:8080",
		"[fe80::1]:8080",
		"[fe80::1%en0]:8080",
		"100.64.0.5:8080",
		"224.0.0.1:8080",
		"8.8.8.8:8080",
		"0.0.0.0:8080",
	}
	for _, s := range invalid {
		if ap, ok := ValidateLANCandidateAddr(s); ok {
			t.Errorf("ValidateLANCandidateAddr(%q) = (%v, true), want false", s, ap)
		}
	}
}

func TestPrivateLANInterfaceFiltering(t *testing.T) {
	ifaces := []net.Interface{
		{Index: 1, Name: "lo0", Flags: net.FlagUp | net.FlagLoopback},
		{Index: 2, Name: "utun3", Flags: net.FlagUp | net.FlagPointToPoint},
		{Index: 3, Name: "en1", Flags: net.FlagBroadcast}, // down
		{Index: 4, Name: "en0", Flags: net.FlagUp | net.FlagBroadcast | net.FlagMulticast},
	}
	addrMap := map[int][]net.Addr{
		1: {mustCIDR("127.0.0.1/8"), mustCIDR("192.168.99.1/24")},
		2: {mustCIDR("10.8.0.2/24"), mustCIDR("100.64.0.1/10"), mustCIDR("198.18.0.1/15")},
		3: {mustCIDR("192.168.50.2/24")},
		4: {
			mustCIDR("169.254.10.20/16"),
			mustCIDR("8.8.8.8/24"),
			mustCIDR("fe80::1/64"),
			mustCIDR("fd00::10/64"),
			mustCIDR("192.168.1.20/24"),
			mustCIDR("192.168.1.20/24"), // duplicate
		},
	}
	getAddrs := func(ifc net.Interface) ([]net.Addr, error) {
		return addrMap[ifc.Index], nil
	}

	ips := privateLANIPsFrom(ifaces, getAddrs)
	if len(ips) != 2 {
		t.Fatalf("privateLANIPsFrom = %v, want 2 entries [192.168.1.20, fd00::10]", ips)
	}
	if ips[0].String() != "192.168.1.20" || ips[1].String() != "fd00::10" {
		t.Fatalf("unexpected IP order/values: %v", ips)
	}

	subnets := privateLANSubnetsFrom(ifaces, getAddrs)
	if len(subnets) != 2 {
		t.Fatalf("privateLANSubnetsFrom = %v, want 2 subnets", subnets)
	}

	// Candidate filtering must accept same-subnet RFC1918/ULA and reject everything else.
	candidates := []string{
		"127.0.0.1:5000",
		"169.254.10.21:5000",
		"100.64.0.5:5000",
		"8.8.8.8:5000",
		"224.0.0.1:5000",
		"10.8.0.3:5000",     // from utun3 (not in localSubnets)
		"192.168.50.3:5000", // from down en1 (not in localSubnets)
		"192.168.1.44:5000", // same subnet as en0
		"[fd00::20]:5001",   // same ULA subnet as en0
		"192.168.1.44:5000", // duplicate
		"[fe80::2]:5002",    // link-local v6
		"192.168.1.45:0",    // port 0
	}
	got := FilterSameSubnetCandidates(candidates, subnets)
	if len(got) != 2 || got[0] != "192.168.1.44:5000" || got[1] != "[fd00::20]:5001" {
		t.Fatalf("FilterSameSubnetCandidates = %v, want [192.168.1.44:5000 [fd00::20]:5001]", got)
	}
}

func TestPrivateLANCandidateCap(t *testing.T) {
	ifaces := []net.Interface{{Index: 1, Name: "en0", Flags: net.FlagUp}}
	var addrs []net.Addr
	for i := 1; i <= 20; i++ {
		addrs = append(addrs, mustCIDR("192.168.1."+strconv.Itoa(i)+"/24"))
	}
	ips := privateLANIPsFrom(ifaces, func(net.Interface) ([]net.Addr, error) { return addrs, nil })
	if len(ips) != protocol.MaxLANCandidates {
		t.Fatalf("len(ips) = %d, want %d", len(ips), protocol.MaxLANCandidates)
	}
}

func TestDialLANRejectsNonPrivate(t *testing.T) {
	bad := []string{
		"127.0.0.1:12345",
		"[::1]:12345",
		"169.254.1.1:12345",
		"100.64.0.1:12345",
		"8.8.8.8:12345",
		"224.0.0.1:12345",
	}
	for _, addr := range bad {
		if conn, err := DialLAN(context.Background(), addr); err == nil {
			_ = conn.Close()
			t.Errorf("DialLAN(%q) succeeded, want rejection", addr)
		}
	}
}

func mustCIDR(s string) *net.IPNet {
	ip, ipNet, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	ipNet.IP = ip
	return ipNet
}
