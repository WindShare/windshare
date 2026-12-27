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

func compareHops(a, b routeHop) int {
	return cmp.Or(cmp.Compare(a.index, b.index), a.gateway.Compare(b.gateway))
}

// A single half can move traffic but grants neither an ICE uplink nor a
// mapping. An empty source is the exit for sources without an override.
type routeExit struct {
	half   routeCoverage
	source netip.Addr
	hop    routeHop
}

type mainExits struct {
	v4, v6 []routeExit
}

func (e mainExits) family(family int) []routeExit {
	if family == 4 {
		return e.v4
	}
	return e.v6
}

// Host and egress consumers narrow the address set independently. A
// source-specific exception cannot outlive its address in either view.
func exitsForAddresses(exits []routeExit, addresses []Address) []routeExit {
	inactive := func(r routeExit) bool {
		return r.source.IsValid() && !slices.ContainsFunc(addresses, func(a Address) bool {
			return r.source == a.IP
		})
	}
	if !slices.ContainsFunc(exits, inactive) {
		return exits
	}
	return slices.DeleteFunc(slices.Clone(exits), inactive)
}

func normalizeExits(exits []routeExit, addresses []Address) []routeExit {
	if len(exits) == 0 {
		return nil
	}
	active := slices.Clone(exits)
	slices.SortFunc(active, func(a, b routeExit) int {
		return cmp.Or(cmp.Compare(a.half, b.half), a.source.Compare(b.source), compareHops(a.hop, b.hop))
	})
	return exitsForAddresses(slices.Compact(active), addresses)
}

// Ordinary /0 snapshots need no extra representation. Expand their best
// equal-cost exits only when comparing against an explicit half decision.
func ordinaryExits(routes []Route, family int) []routeExit {
	var exits []routeExit
	var best uint32
	for _, r := range routes {
		if r.Family != family || r.Origin != RouteMain {
			continue
		}
		if len(exits) != 0 && r.Metric != best {
			break
		}
		best = r.Metric
		exits = append(exits, routeExit{half: lowerHalf, hop: r.hop()})
	}
	for _, exit := range exits {
		exit.half = upperHalf
		exits = append(exits, exit)
	}
	return exits
}

func (s State) sameExits(other State) bool {
	for _, family := range [...]int{4, 6} {
		a, b := s.exits.family(family), other.exits.family(family)
		if slices.Equal(a, b) {
			continue
		}
		if len(a) == 0 {
			a = ordinaryExits(s.Routes, family)
		} else if len(b) == 0 {
			b = ordinaryExits(other.Routes, family)
		}
		if !slices.Equal(exitsForAddresses(a, s.Addresses), exitsForAddresses(b, other.Addresses)) {
			return false
		}
	}
	return true
}

type routeView uint8

const (
	outboundRoutes routeView = iota
	boundRoutes
)

func (v routeView) equal(a, b State) bool {
	if !a.sameLinks(b) || len(a.Routes) != len(b.Routes) {
		return false
	}
	return slices.Equal(a.Routes, b.Routes) || slices.Equal(v.forwardingOrder(a, b.exits), v.forwardingOrder(b, a.exits))
}

// Explicit exits already capture destination, source and cost precedence.
// Compare their binding and gateway identities separately from ICE rank.
// Other families and policy tables retain their own relative order and ties.
func (v routeView) forwardingOrder(s State, other mainExits) []Route {
	view := slices.Clone(s.Routes)
	var previous Route
	var rank uint32
	for i, route := range s.Routes {
		if route.Scope != ScopeUnspecified {
			// A change in where unbound traffic goes cannot revoke a socket
			// on the same interface with the same usable next hop.
			if v == boundRoutes {
				view[i].Scope = ScopeInterface
				view[i].destinationBits = 0
			}
			continue
		}
		if route.Origin == RouteMain && (len(s.exits.family(route.Family)) > 0 || len(other.family(route.Family)) > 0) {
			view[i].Metric = 0
			view[i].destinationBits = 0
			continue
		}
		switch {
		case route.Family != previous.Family || route.Origin != previous.Origin:
			rank = 0
		case route.Metric != previous.Metric:
			rank++
		}
		view[i].Metric = rank
		previous = route
	}
	slices.SortFunc(view, compareRoutes)
	return view
}
