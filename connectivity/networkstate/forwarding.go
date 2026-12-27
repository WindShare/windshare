package networkstate

import (
	"cmp"
	"net/netip"
	"slices"
)

type routeHop struct {
	index   int
	gateway netip.Addr
}

func (r Route) hop() routeHop { return routeHop{r.InterfaceIndex, r.Gateway} }

// Forwarding competes across interfaces. A single /1 can redirect traffic
// from a local source without granting any interface a full default.
type mainTable struct {
	defaults, lower, upper []Route
}

type routeExit struct {
	source netip.Addr
	half   routeCoverage
	hop    routeHop
}

func (m mainTable) exits(addresses []Address) []routeExit {
	// Most sources have one winner per destination half. Equal-cost
	// alternatives can grow the slice without a second pass over the table.
	const halvesPerSource = 2
	exits := make([]routeExit, 0, halvesPerSource*len(addresses))
	for _, a := range addresses {
		// A link-local address can serve router discovery but is never
		// the source of traffic to a remote destination via a default.
		if !a.IP.IsGlobalUnicast() {
			continue
		}
		exits = m.appendHalf(exits, a.IP, lowerHalf, m.lower)
		exits = m.appendHalf(exits, a.IP, upperHalf, m.upper)
	}
	slices.SortFunc(exits, func(a, b routeExit) int {
		return cmp.Or(a.source.Compare(b.source), cmp.Compare(a.half, b.half),
			cmp.Compare(a.hop.index, b.hop.index), a.hop.gateway.Compare(b.hop.gateway))
	})
	return slices.Compact(exits)
}

func (m mainTable) appendHalf(out []routeExit, ip netip.Addr, half routeCoverage, specific []Route) []routeExit {
	// Destination specificity wins before source specificity or cost.
	if next := appendWinners(out, ip, half, specific); len(next) != len(out) {
		return next
	}
	return appendWinners(out, ip, half, m.defaults)
}

func appendWinners(out []routeExit, ip netip.Addr, half routeCoverage, routes []Route) []routeExit {
	start := len(out)
	var best Route
	for _, r := range routes {
		// Darwin reports scope, and policy lookups already identify a
		// source and transport. Neither competes in the metric table.
		if r.Origin != RouteMain || r.Scope != ScopeUnspecified || !r.matchesSource(ip) {
			continue
		}
		order := cmp.Or(r.compareSpecificity(best), cmp.Compare(best.Metric, r.Metric))
		switch {
		case len(out) == start || order > 0:
			best = r
			out = out[:start]
		case order < 0:
			continue
		}
		out = append(out, routeExit{source: ip, half: half, hop: r.hop()})
	}
	return out
}

// Ordinary defaults need no second copy on every poll. Linux resolves
// selectors before collapsing /1 pairs and binding prefixes to interfaces.
func (s State) forwarding() []routeExit {
	if s.exits == nil {
		return mainTable{defaults: s.Routes}.exits(s.Addresses)
	}
	// Host and outbound consumers can independently narrow the source set.
	inactive := func(e routeExit) bool {
		return !slices.ContainsFunc(s.Addresses, func(a Address) bool { return a.IP == e.source })
	}
	if !slices.ContainsFunc(s.exits, inactive) {
		return s.exits
	}
	return slices.DeleteFunc(slices.Clone(s.exits), inactive)
}

// Darwin scope describes unbound traffic. A global tunnel can carry
// other interfaces' traffic without an address of its own.
func (s State) scopedDefaults() []Route {
	var scoped []Route
	for _, r := range s.Routes {
		if r.Scope != ScopeUnspecified {
			scoped = append(scoped, r)
		}
	}
	return scoped
}

type routeBinding struct {
	source netip.Addr
	hop    routeHop
	origin RouteOrigin
}

// An interface-wide default and a set of exact source routes can grant
// exactly the same sockets and gateway mappings. Compare those grants once
// per local address, independently of the order for new allocations.
func (s State) bindings() map[routeBinding]struct{} {
	bindings := make(map[routeBinding]struct{})
	for _, r := range s.Routes {
		for _, a := range s.Addresses {
			if a.IP.IsGlobalUnicast() && r.AppliesTo(a.InterfaceIndex, a.IP) {
				bindings[routeBinding{a.IP, r.hop(), r.Origin}] = struct{}{}
			}
		}
	}
	return bindings
}
