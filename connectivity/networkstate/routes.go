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

// Route describes a default egress. In raw State, Source can be a prefix
// from the main table. Snapshot resolves it to a single local IP or leaves
// it unset for an interface-wide default. A policy lookup proves one IP.
type Route struct {
	Source         netip.Prefix
	Origin         RouteOrigin
	InterfaceIndex int
	Gateway        netip.Addr
	Family         int
	Metric         uint32
	// Metric ranks whole-interface candidates. A change of exit for
	// just one destination half must also invalidate the live plan.
	split splitPreference
}

type halfPreference uint8

type splitPreference struct {
	lower, upper halfPreference
}

func (r Route) AppliesTo(index int, ip netip.Addr) bool {
	return r.InterfaceIndex == index && (!r.Source.IsValid() || r.Source.Contains(ip)) &&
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
		route.Gateway = route.Gateway.Unmap()
		normalized = append(normalized, route)
	}
	normalized = bindRouteSources(normalized, addresses)
	if len(normalized) == 0 {
		return nil
	}
	slices.SortFunc(normalized, func(a, b Route) int {
		if n := cmp.Compare(a.Family, b.Family); n != 0 {
			return n
		}
		if n := cmp.Or(cmp.Compare(a.Origin, b.Origin), cmp.Compare(a.Metric, b.Metric)); n != 0 {
			return n
		}
		if n := cmp.Compare(a.InterfaceIndex, b.InterfaceIndex); n != 0 {
			return n
		}
		return cmp.Or(a.Gateway.Compare(b.Gateway), a.Source.Compare(b.Source),
			cmp.Compare(a.split.lower, b.split.lower), cmp.Compare(a.split.upper, b.split.upper))
	})
	return slices.Compact(normalized)
}

// Destination specificity takes precedence over source specificity. A
// source-specific /0 cannot hide an applicable pair of /1s on the link.
func (r Route) destinationBits() int {
	if r.split == (splitPreference{}) {
		return 0
	}
	return 1
}

func (r Route) compareSpecificity(other Route) int {
	return cmp.Or(cmp.Compare(r.destinationBits(), other.destinationBits()), cmp.Compare(r.Source.Bits(), other.Source.Bits()))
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
