// Package tailnet knows which addresses belong to Tailscale.
package tailnet

import "net/netip"

var (
	v4 = netip.MustParsePrefix("100.64.0.0/10")
	v6 = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// Contains reports whether ip is in Tailscale's address ranges.
func Contains(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	return v4.Contains(ip) || v6.Contains(ip)
}

// Public reports whether ip is reachable from the internet.
func Public(ip netip.Addr) bool {
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !Contains(ip)
}
