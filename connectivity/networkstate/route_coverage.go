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
