package networkstate

import "net/netip"

// A single half can compete for traffic but cannot establish an uplink.
// Keep a literal /0 distinct from two more-specific routes on the same link.
type routeCoverage uint8

const (
	defaultPrefix routeCoverage = 1 << iota
	lowerHalf
	upperHalf
	splitDefault = lowerHalf | upperHalf
)

var (
	ipv4UpperHalf = netip.MustParseAddr("128.0.0.0")
	ipv6UpperHalf = netip.MustParseAddr("8000::")
)

func onLinkPrefix(ip netip.Addr, bits uint8) netip.Prefix {
	if bits <= 1 || int(bits) >= ip.BitLen() || !ip.IsGlobalUnicast() {
		return netip.Prefix{}
	}
	return netip.PrefixFrom(ip, int(bits)).Masked()
}

func destinationHalf(dst netip.Addr) routeCoverage {
	upper := ipv6UpperHalf
	if dst.Is4() {
		upper = ipv4UpperHalf
	}
	if dst.Compare(upper) >= 0 {
		return upperHalf
	}
	return lowerHalf
}

func defaultCoverage(dst netip.Addr, bits uint8) routeCoverage {
	switch bits {
	case 0:
		if dst.IsUnspecified() {
			return defaultPrefix
		}
	case 1:
		switch {
		case dst.IsUnspecified():
			return lowerHalf
		case dst == ipv4UpperHalf || dst == ipv6UpperHalf:
			return upperHalf
		}
	}
	return 0
}
