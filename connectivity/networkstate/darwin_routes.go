package networkstate

import "net/netip"

// Darwin has no comparable numeric route metrics. Stable ranks preserve a
// change of primary physical uplink even while a VPN covers both /1s.
const (
	darwinRouteMetricSplit uint32 = iota
	darwinRouteMetricGlobal
	darwinRouteMetricScoped
)

type darwinRouteKey struct {
	family  int
	index   int
	gateway netip.Addr
}

var darwinLinkLocalAnycastGateway = netip.MustParseAddr("fe80::")

// An absent BSD mask is valid for a zero destination. A /1 must have
// exactly the high bit set, both in its mask and in the upper half's base.
func darwinRoutePrefix(dst, mask netip.Addr) routeCoverage {
	if !dst.IsValid() || dst.Is4In6() || (mask.IsValid() && mask.BitLen() != dst.BitLen()) {
		return 0
	}
	if !mask.IsValid() || mask.IsUnspecified() {
		return defaultCoverage(dst, 0)
	}
	if mask != ipv4UpperHalf && mask != ipv6UpperHalf {
		return 0
	}
	return defaultCoverage(dst, 1)
}

// A scoped half cannot complete a global half. Only routes sharing the
// entire next hop can jointly establish a default, including on one NIC.
type darwinRouteCoverage struct {
	global, scoped routeCoverage
}

func (c darwinRouteCoverage) metric() (uint32, bool) {
	switch {
	case c.global&splitDefault == splitDefault:
		return darwinRouteMetricSplit, true
	case c.global&defaultPrefix != 0:
		return darwinRouteMetricGlobal, true
	case c.scoped&defaultPrefix != 0 || c.scoped&splitDefault == splitDefault:
		return darwinRouteMetricScoped, true
	default:
		return 0, false
	}
}

type darwinRouteCollector struct {
	order    []darwinRouteKey
	coverage map[darwinRouteKey]darwinRouteCoverage
}

func (c *darwinRouteCollector) add(key darwinRouteKey, scoped bool, prefix routeCoverage) {
	if c.coverage == nil {
		c.coverage = make(map[darwinRouteKey]darwinRouteCoverage)
	}
	entry, seen := c.coverage[key]
	if !seen {
		c.order = append(c.order, key)
	}
	if scoped {
		entry.scoped |= prefix
	} else {
		entry.global |= prefix
	}
	c.coverage[key] = entry
}

func (c *darwinRouteCollector) defaults() []Route {
	routes := make([]Route, 0, len(c.order))
	for _, key := range c.order {
		if metric, ok := c.coverage[key].metric(); ok {
			routes = append(routes, Route{Family: key.family, InterfaceIndex: key.index, Gateway: key.gateway, Metric: metric})
		}
	}
	return routes
}

func darwinNormalizeRouteGateway(gateway netip.Addr, viaGateway, allowDirect bool) (netip.Addr, bool) {
	if gateway.IsLoopback() || gateway.IsMulticast() {
		return netip.Addr{}, false
	}
	// Idle tunnels often have a scoped fe80::%utunN placeholder. It is
	// never a router for PCP, even on a genuine global tunnel default.
	if viaGateway && gateway.IsValid() && !gateway.IsUnspecified() && gateway.WithZone("") != darwinLinkLocalAnycastGateway {
		return gateway, true
	}
	return netip.Addr{}, allowDirect
}
