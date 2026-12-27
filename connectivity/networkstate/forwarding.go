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
	// A strong-host egress can only send packets sourced on its own link.
	// Keep that restriction out of unbound lookups and ICE candidate rank.
	strongHost map[routeLink]bool
}

const halvesPerSource = 2

type routeExit struct {
	source routeSource
	half   routeCoverage
	hop    routeHop
}

type routeSource struct {
	index int
	ip    netip.Addr
}

type connectedRoute struct {
	source routeSource
	prefix netip.Prefix
}

func (s State) connectedRoutes() []connectedRoute {
	var routes []connectedRoute
	for _, a := range s.Addresses {
		if a.OnLinkPrefix.IsValid() {
			routes = append(routes, connectedRoute{routeSource{a.InterfaceIndex, a.IP}, a.OnLinkPrefix})
		}
	}
	return routes
}

// A lower metric can choose a forwarding path without disqualifying any
// backup. Only a stricter prefix on the source's own link can do that.
type splitCoverage map[routeSource]routeSpecificity

func (c splitCoverage) shadowsAny(r Route, addresses []Address) bool {
	// Keep an interface-wide route compact unless a usable source actually
	// loses it. Tentative or expired addresses must not affect normalization.
	return len(c) != 0 && slices.ContainsFunc(addresses, func(a Address) bool {
		return r.AppliesTo(a.InterfaceIndex, a.IP) && c[routeSource{a.InterfaceIndex, a.IP}].compare(r.specificity()) > 0
	})
}

func (m mainTable) resolve(addresses []Address) ([]routeExit, splitCoverage) {
	// Most sources have one winner per destination half. Equal-cost
	// alternatives can grow the slice without a second pass over the table.
	exits := make([]routeExit, 0, halvesPerSource*len(addresses))
	var cover splitCoverage
	for _, a := range addresses {
		// A link-local address can serve router discovery but is never
		// the source of traffic to a remote destination via a default.
		if !a.IP.IsGlobalUnicast() {
			continue
		}
		var lower, upper routeSpecificity
		exits, lower = m.appendHalf(exits, a, lowerHalf, m.lower)
		exits, upper = m.appendHalf(exits, a, upperHalf, m.upper)
		if lower.destinationBits == 0 || upper.destinationBits == 0 {
			continue
		}
		// candidateDefaults handles unrestricted halves once for the whole link.
		if lower.sourceBits == 0 && upper.sourceBits == 0 {
			continue
		}
		if cover == nil {
			cover = make(splitCoverage)
		}
		// A candidate survives if either half is still applicable. Its
		// source selector only needs to match the less specific half.
		cover[routeSource{a.InterfaceIndex, a.IP}] = routeSpecificity{
			destinationBits: lower.destinationBits,
			sourceBits:      min(lower.sourceBits, upper.sourceBits),
		}
	}
	return canonicalExits(exits), cover
}

func canonicalExits(exits []routeExit) []routeExit {
	slices.SortFunc(exits, func(a, b routeExit) int {
		return cmp.Or(a.source.ip.Compare(b.source.ip), cmp.Compare(a.source.index, b.source.index), cmp.Compare(a.half, b.half),
			cmp.Compare(a.hop.index, b.hop.index), a.hop.gateway.Compare(b.hop.gateway))
	})
	return slices.Compact(exits)
}

func (m mainTable) appendHalf(out []routeExit, a Address, half routeCoverage, specific []Route) ([]routeExit, routeSpecificity) {
	// Destination specificity wins before source specificity or cost.
	if len(specific) != 0 {
		if next, local := m.appendWinners(out, a, half, specific); len(next) != len(out) {
			return next, local
		}
	}
	return m.appendWinners(out, a, half, m.defaults)
}

func (m mainTable) appendWinners(out []routeExit, a Address, half routeCoverage, routes []Route) ([]routeExit, routeSpecificity) {
	start := len(out)
	var best, local routeSpecificity
	var metric uint32
	for _, r := range routes {
		// Darwin reports scope, and policy lookups already identify a
		// source and transport. Neither competes in the metric table.
		if r.Origin != RouteMain || r.Scope != ScopeUnspecified || !r.matchesSource(a.IP) {
			continue
		}
		if r.InterfaceIndex != a.InterfaceIndex && m.strongHost[r.link()] {
			continue
		}
		prefix := r.specificity()
		if prefix.destinationBits != 0 && r.InterfaceIndex == a.InterfaceIndex && prefix.compare(local) > 0 {
			local = prefix
		}
		order := cmp.Or(prefix.compare(best), cmp.Compare(metric, r.Metric))
		switch {
		case len(out) == start || order > 0:
			best, metric = prefix, r.Metric
			out = out[:start]
		case order < 0:
			continue
		}
		out = append(out, routeExit{source: routeSource{a.InterfaceIndex, a.IP}, half: half, hop: r.hop()})
	}
	return out, local
}

// The same immutable slice serves both lookups unless a source bind
// restricts the eligible links. An empty result always means no exit.
type forwardingPaths struct {
	bound, unbound []routeExit
}

func (p *forwardingPaths) equal(other *forwardingPaths) bool {
	return p == other || (p != nil && other != nil &&
		slices.Equal(p.bound, other.bound) && slices.Equal(p.unbound, other.unbound))
}

func (m mainTable) resolvePaths(addresses []Address) (*forwardingPaths, splitCoverage) {
	bound, cover := m.resolve(addresses)
	paths := &forwardingPaths{bound: bound, unbound: bound}
	if len(m.strongHost) > 0 {
		m.strongHost = nil
		paths.unbound, _ = m.resolve(addresses)
	}
	return paths, cover
}

func (s State) forwardingPaths() *forwardingPaths {
	if s.paths != nil {
		return s.paths
	}
	table := s.table
	if table == nil {
		table = &mainTable{defaults: s.Routes}
	}
	paths, _ := table.resolvePaths(s.Addresses)
	return paths
}

// Consumers narrow the same observation independently. An IP can be on
// several adapters, only one of which may be in the narrower view.
func (s State) activeExits(exits []routeExit) []routeExit {
	if s.paths == nil {
		return exits
	}
	inactive := func(e routeExit) bool {
		// A wildcard lookup belongs to the address family, even when the
		// chosen tunnel has no ICE source of its own.
		if e.source.ip.IsUnspecified() {
			return false
		}
		return !slices.ContainsFunc(s.Addresses, func(a Address) bool {
			return a.InterfaceIndex == e.source.index && a.IP == e.source.ip
		})
	}
	if !slices.ContainsFunc(exits, inactive) {
		return exits
	}
	return slices.DeleteFunc(slices.Clone(exits), inactive)
}

func (s State) forwarding() []routeExit { return s.activeExits(s.forwardingPaths().bound) }

func (s State) unboundForwarding() []routeExit { return s.activeExits(s.forwardingPaths().unbound) }

func (s State) sameForwardingPaths(other State) bool {
	a, b := s.forwardingPaths(), other.forwardingPaths()
	return slices.Equal(s.activeExits(a.bound), other.activeExits(b.bound)) &&
		slices.Equal(s.activeExits(a.unbound), other.activeExits(b.unbound))
}

// GainsExit compares effective next hops and source-specific gateway grants.
// Losing a backup or reordering equivalent routes gives a failed bind no new
// opportunity, even though a live socket may need its old grant revalidated.
func (s State) GainsExit(previous State, ip netip.Addr) bool {
	before, after := previous.forSource(ip), s.forSource(ip)
	oldExits := before.forwarding()
	for _, exit := range after.forwarding() {
		if !slices.Contains(oldExits, exit) {
			return true
		}
	}
	oldBindings := before.bindings()
	for binding := range after.bindings() {
		if _, existed := oldBindings[binding]; !existed {
			return true
		}
	}
	return false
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
