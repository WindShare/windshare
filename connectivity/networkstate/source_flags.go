//go:build !windows

package networkstate

import "net"

// interfaceClassFromFlags maps point-to-point interfaces (Linux tun/wg/ppp,
// macOS utun*/ipsec*/ppp*) to "vpn" when richer adapter types are unavailable.
func interfaceClassFromFlags(flags net.Flags) string {
	if flags&net.FlagPointToPoint != 0 {
		return "vpn"
	}
	return "unknown"
}
