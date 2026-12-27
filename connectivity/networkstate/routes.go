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
	// A complementary pair covers the whole family but wins over a /0
	// by destination specificity, independently of its scope and cost.
	destinationBits uint8
}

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

func normalizeRoutes(routes []Route, addresses []Address) []Route {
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
	normalized = bindRouteSources(normalized, addresses)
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

// Destination specificity takes precedence over source specificity. A
// source-specific /0 cannot hide an applicable pair of /1s on the link.
func (r Route) compareSpecificity(other Route) int {
	return cmp.Or(cmp.Compare(r.destinationBits, other.destinationBits), cmp.Compare(r.Source.Bits(), other.Source.Bits()))
}

// Only prefixes in the same table compete for specificity. Keep policy
// observations alongside the main default so consumers can distinguish
// transport-specific evidence from an interface-wide route.
func bindRouteSources(routes []Route, addresses []Address) []Route {
	type link struct {
		index int
		v4    bool
	}
	scoped := make(map[link][]Route)
	for _, r := range routes {
		if r.Source.IsValid() {
			scoped[link{r.InterfaceIndex, r.Family == 4}] = nil
		}
	}
	if len(scoped) == 0 {
		return routes
	}
	bound := routes[:0]
	for _, r := range routes {
		k := link{r.InterfaceIndex, r.Family == 4}
		if _, ok := scoped[k]; ok {
			scoped[k] = append(scoped[k], r)
		} else {
			bound = append(bound, r)
		}
	}
	for _, a := range addresses {
		group := scoped[link{a.InterfaceIndex, a.IP.Is4()}]
		var best Route
		for _, r := range group {
			if r.Origin == RouteMain && r.AppliesTo(a.InterfaceIndex, a.IP) && r.compareSpecificity(best) > 0 {
				best = r
			}
		}
		for _, r := range group {
			if !r.AppliesTo(a.InterfaceIndex, a.IP) || (r.Origin == RouteMain && r.compareSpecificity(best) != 0) {
				continue
			}
			r.Source = netip.PrefixFrom(a.IP, a.IP.BitLen())
			bound = append(bound, r)
		}
	}
	return bound
}
