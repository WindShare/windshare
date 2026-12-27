package networkstate

import (
	"cmp"
	"net/netip"
	"slices"
)

type RouteOrigin uint8

const (
	RouteMain RouteOrigin = iota
	// Policy samples are local to a source and transport. They can coexist
	// with a main-table default even when all three gateways differ.
	RoutePolicyUDP
	RoutePolicyTCP
)

// RouteScope distinguishes explicit interface scoping from platforms that
// report only numeric costs. A scoped default can still serve its own link.
type RouteScope uint8

const (
	ScopeUnspecified RouteScope = iota
	ScopeGlobal
	ScopeInterface
)

// Route describes a default egress. In raw State, Source can be a prefix
// from the main table. Snapshot resolves it to a single local IP or leaves
// it unset for an interface-wide default. A policy lookup proves one IP.
// Gateway is the forwarding next hop, which can belong to another family.
type Route struct {
	Source         netip.Prefix
	Origin         RouteOrigin
	Scope          RouteScope
	InterfaceIndex int
	Gateway        netip.Addr
	Family         int
	Metric         uint32
	// A complementary pair retains the specificity of its individual
	// halves so a literal /0 cannot outrank it by source or cost.
	destinationBits uint8
}

type routeLink struct {
	index int
	v4    bool
}

func (r Route) link() routeLink   { return routeLink{r.InterfaceIndex, r.Family == 4} }
func (a Address) link() routeLink { return routeLink{a.InterfaceIndex, a.IP.Is4()} }

// ComparePreference ranks routes for new candidates. Darwin reports scope
// instead of cost. Only global pairs outrank ordinary global defaults, and
// both kinds of interface-scoped default remain secondary.
func (r Route) ComparePreference(other Route) int {
	if r.Scope != other.Scope {
		return cmp.Compare(r.Scope, other.Scope)
	}
	if r.Scope == ScopeGlobal && r.destinationBits != other.destinationBits {
		return cmp.Compare(other.destinationBits, r.destinationBits)
	}
	return cmp.Compare(r.Metric, other.Metric)
}

func (r Route) AppliesTo(index int, ip netip.Addr) bool {
	return r.InterfaceIndex == index && r.matchesSource(ip)
}

func (r Route) matchesSource(ip netip.Addr) bool {
	return (!r.Source.IsValid() || r.Source.Contains(ip)) &&
		((r.Family == 4 && ip.Is4()) || (r.Family == 6 && ip.Is6()))
}

func normalizeRoutes(routes []Route, addresses []Address, cover splitCoverage) []Route {
	if len(routes) == 0 {
		return nil
	}
	normalized := make([]Route, 0, len(routes))
	for _, route := range routes {
		// Routes without a valid egress interface or IP family (such as Linux
		// ECMP routes without RTA_OIF) cannot bind addresses or gateways.
		if route.InterfaceIndex <= 0 || (route.Family != 4 && route.Family != 6) {
			continue
		}
		if route.Origin > RoutePolicyTCP || (route.Origin != RouteMain && !route.Source.IsSingleIP()) {
			continue
		}
		route.Source = route.Source.Masked()
		// An inapplicable selector must not force the whole interface's
		// defaults to expand into per-IP candidates. Cross-link forwarding
		// has already been resolved against the original main table.
		if route.Source.IsValid() && !slices.ContainsFunc(addresses, func(a Address) bool {
			return route.AppliesTo(a.InterfaceIndex, a.IP)
		}) {
			continue
		}
		route.Gateway = route.Gateway.Unmap()
		normalized = append(normalized, route)
	}
	normalized = bindRouteSources(normalized, addresses, cover)
	if len(normalized) == 0 {
		return nil
	}
	slices.SortFunc(normalized, compareRoutes)
	return slices.Compact(normalized)
}

func compareRoutes(a, b Route) int {
	if n := cmp.Or(cmp.Compare(a.Family, b.Family), cmp.Compare(a.Origin, b.Origin),
		a.ComparePreference(b), cmp.Compare(a.InterfaceIndex, b.InterfaceIndex)); n != 0 {
		return n
	}
	return cmp.Or(a.Gateway.Compare(b.Gateway), a.Source.Compare(b.Source), cmp.Compare(a.destinationBits, b.destinationBits))
}

type routeSpecificity struct {
	destinationBits uint8
	sourceBits      int
}

func (r Route) specificity() routeSpecificity {
	return routeSpecificity{r.destinationBits, max(0, r.Source.Bits())}
}

// A source-specific /0 cannot hide an applicable pair of /1s on the link.
func (p routeSpecificity) compare(other routeSpecificity) int {
	return cmp.Or(cmp.Compare(p.destinationBits, other.destinationBits), cmp.Compare(p.sourceBits, other.sourceBits))
}

// Only prefixes in the same table compete for specificity. Keep policy
// observations alongside the main default so consumers can distinguish
// transport-specific evidence from an interface-wide route.
func bindRouteSources(routes []Route, addresses []Address, cover splitCoverage) []Route {
	scoped := make(map[routeLink][]Route)
	for _, r := range routes {
		if r.Source.IsValid() || cover.shadowsAny(r, addresses) {
			scoped[r.link()] = nil
		}
	}
	if len(scoped) == 0 {
		return routes
	}
	bound := routes[:0]
	for _, r := range routes {
		k := r.link()
		if _, ok := scoped[k]; ok {
			scoped[k] = append(scoped[k], r)
		} else {
			bound = append(bound, r)
		}
	}
	for _, a := range addresses {
		// Link-local addresses can bind discovery sockets, but cannot
		// supply a source grant for a remote default route.
		if !a.IP.IsGlobalUnicast() {
			continue
		}
		group := scoped[a.link()]
		best := cover[routeSource{a.InterfaceIndex, a.IP}]
		for _, r := range group {
			if r.Origin == RouteMain && r.AppliesTo(a.InterfaceIndex, a.IP) && r.specificity().compare(best) > 0 {
				best = r.specificity()
			}
		}
		for _, r := range group {
			if !r.AppliesTo(a.InterfaceIndex, a.IP) || (r.Origin == RouteMain && r.specificity() != best) {
				continue
			}
			r.Source = netip.PrefixFrom(a.IP, a.IP.BitLen())
			bound = append(bound, r)
		}
	}
	return bound
}
