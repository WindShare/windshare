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

func (k darwinRouteKey) link() routeLink { return routeLink{k.index, k.family == 4} }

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

type darwinRouteCoverage struct {
	global, scoped routeCoverage
}

// Either scope can supply a more specific route for a bound lookup.
// Only a complete pair in one scope can displace an entire default.
func (c darwinRouteCoverage) covers(halves routeCoverage) bool {
	return c.global&halves == halves || c.scoped&halves == halves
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
		link := key.link()
		full := links[link]
		full.global |= coverage.global
		full.scoped |= coverage.scoped
		links[link] = full
	}
	state := State{Addresses: addresses, Routes: make([]Route, 0, len(c.order))}
	state.paths = c.forwardingPaths(addresses, links)
	for _, key := range c.order {
		full := links[key.link()]
		grant := c.coverage[key]
		// A global pair also wins scoped lookups on this link. A scoped
		// pair cannot supersede the global default for unbound traffic.
		if full.global&splitDefault == splitDefault {
			grant.global &^= defaultPrefix
		}
		if full.covers(splitDefault) {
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
		link := key.link()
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

// Darwin's scoped lookup prefers a matching interface route at equal
// specificity. A scoped /0 cannot displace a more specific global /1.
func (available darwinRouteCoverage) selects(hop darwinRouteCoverage, half routeCoverage) bool {
	prefix := defaultPrefix
	if available.covers(half) {
		prefix = half
	}
	if available.scoped&prefix != 0 {
		return hop.scoped&prefix != 0
	}
	return hop.global&prefix != 0
}

func (available darwinRouteCoverage) appendExits(out []routeExit, source routeSource, hop routeHop, routes darwinRouteCoverage) []routeExit {
	for _, half := range [...]routeCoverage{lowerHalf, upperHalf} {
		if available.selects(routes, half) {
			out = append(out, routeExit{source, half, hop})
		}
	}
	return out
}

func (c *darwinRouteCollector) forwardingPaths(addresses []Address, links map[routeLink]darwinRouteCoverage) *forwardingPaths {
	if len(c.coverage) == 0 {
		return nil
	}
	// Global redirects compete across links for unbound traffic. A socket
	// with a local source needs the longest matching route on its own link.
	global := make(map[int]routeCoverage)
	for key, routes := range c.coverage {
		global[key.family] |= routes.global
	}
	paths := forwardingPaths{
		bound:   make([]routeExit, 0, halvesPerSource*len(addresses)),
		unbound: make([]routeExit, 0, halvesPerSource*len(global)),
	}
	for key, routes := range c.coverage {
		link := key.link()
		hop := routeHop{key.index, key.gateway}
		wildcard := netip.IPv6Unspecified()
		if link.v4 {
			wildcard = netip.IPv4Unspecified()
		}
		unbound := darwinRouteCoverage{global: global[key.family]}
		paths.unbound = unbound.appendExits(paths.unbound, routeSource{ip: wildcard}, hop, routes)
		for _, a := range addresses {
			if a.link() == link && a.IP.IsGlobalUnicast() {
				paths.bound = links[link].appendExits(paths.bound, routeSource{key.index, a.IP}, hop, routes)
			}
		}
	}
	// Preserve ties so boundHop can decline to certify an ambiguous path.
	paths.bound = canonicalExits(paths.bound)
	paths.unbound = canonicalExits(paths.unbound)
	return &paths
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
