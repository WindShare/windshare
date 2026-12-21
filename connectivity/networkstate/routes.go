package networkstate

import (
	"cmp"
	"net/netip"
	"slices"
)

type RouteOrigin uint8

const (
	RouteMain RouteOrigin = iota
	RoutePolicy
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
}

func (r Route) AppliesTo(index int, ip netip.Addr) bool {
	return r.InterfaceIndex == index && (!r.Source.IsValid() || r.Source.Contains(ip)) &&
		((r.Family == 4 && ip.Is4()) || (r.Family == 6 && ip.Is6()))
}

// Metrics on a policy table cannot displace a main-table uplink.
func (r Route) ComparePreference(other Route) int {
	return cmp.Or(cmp.Compare(r.Origin, other.Origin), cmp.Compare(r.Metric, other.Metric))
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
		if route.Origin == RoutePolicy && !route.Source.IsSingleIP() {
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
		if n := a.ComparePreference(b); n != 0 {
			return n
		}
		if n := cmp.Compare(a.InterfaceIndex, b.InterfaceIndex); n != 0 {
			return n
		}
		return cmp.Or(a.Gateway.Compare(b.Gateway), a.Source.Compare(b.Source))
	})
	return slices.Compact(normalized)
}

// Project overlapping defaults once, before routing facts reach ICE, gateway
// discovery and diagnostics. Expired sources leave the generation with
// their routes. Unscoped links retain their interface-wide defaults.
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
		start := len(bound)
		var best Route
		for _, r := range group {
			if !r.AppliesTo(a.InterfaceIndex, a.IP) {
				continue
			}
			// A confirmed policy decision overrides even a matching main-table
			// host prefix. Equally specific alternatives retain failover.
			scope := cmp.Or(cmp.Compare(r.Source.Bits(), best.Source.Bits()), cmp.Compare(r.Origin, best.Origin))
			if scope < 0 {
				continue
			}
			if scope > 0 {
				best = r
				bound = bound[:start]
			}
			r.Source = netip.PrefixFrom(a.IP, a.IP.BitLen())
			bound = append(bound, r)
		}
	}
	return bound
}
