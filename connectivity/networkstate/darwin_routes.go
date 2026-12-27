package networkstate

import (
	"net/netip"
	"slices"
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

// A scoped half cannot complete a global half, even on the same link.
type darwinRouteCoverage struct {
	global, scoped routeCoverage
}

func (c darwinRouteCoverage) effectiveDefault() (RouteScope, uint8) {
	switch {
	case c.global&splitDefault == splitDefault:
		return ScopeGlobal, 1
	case c.global&defaultPrefix != 0:
		return ScopeGlobal, 0
	case c.scoped&splitDefault == splitDefault:
		return ScopeInterface, 1
	case c.scoped&defaultPrefix != 0:
		return ScopeInterface, 0
	default:
		return ScopeUnspecified, 0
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

func (c *darwinRouteCollector) state(addresses []Address) State {
	// Two different next hops can shadow a default. Resolve link coverage
	// within each scope before evaluating an individual router's grant.
	links := make(map[routeLink]darwinRouteCoverage)
	for key, coverage := range c.coverage {
		link := routeLink{key.index, key.family == 4}
		full := links[link]
		full.global |= coverage.global
		full.scoped |= coverage.scoped
		links[link] = full
	}
	state := State{Addresses: addresses, Routes: make([]Route, 0, len(c.order))}
	for _, key := range c.order {
		full := links[routeLink{key.index, key.family == 4}]
		grant := c.coverage[key]
		if full.global&splitDefault == splitDefault {
			grant.global &^= defaultPrefix
		}
		if full.scoped&splitDefault == splitDefault {
			grant.scoped &^= defaultPrefix
		}
		if scope, bits := grant.effectiveDefault(); scope != ScopeUnspecified {
			state.Routes = append(state.Routes, Route{
				Family: key.family, InterfaceIndex: key.index, Gateway: key.gateway,
				Scope: scope, destinationBits: bits,
			})
		}
	}
	for _, key := range c.order {
		link := routeLink{key.index, key.family == 4}
		scope, bits := links[link].effectiveDefault()
		delete(links, link)
		if bits != 0 && !slices.ContainsFunc(state.Routes, func(r Route) bool {
			return r.link() == link && r.Scope == scope && r.destinationBits == bits
		}) {
			state.uplinks = append(state.uplinks, Route{Family: key.family, InterfaceIndex: key.index, Scope: scope, destinationBits: bits})
		}
	}
	slices.SortFunc(state.uplinks, compareRoutes)
	return state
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
