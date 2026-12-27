package networkstate

import (
	"cmp"
	"net/netip"
	"slices"
)

// A partial redirect affects live traffic without granting its next hop a
// default route, public discovery, or mapping eligibility.
type routeRedirect struct {
	family   int
	source   netip.Prefix
	coverage routeCoverage
	index    int
	gateway  netip.Addr
}

func normalizeRedirects(redirects []routeRedirect, addresses []Address) []routeRedirect {
	if len(redirects) == 0 {
		return nil
	}
	active := slices.DeleteFunc(slices.Clone(redirects), func(r routeRedirect) bool {
		return r.source.IsValid() && !slices.ContainsFunc(addresses, func(a Address) bool {
			return r.source.Contains(a.IP)
		})
	})
	slices.SortFunc(active, func(a, b routeRedirect) int {
		return cmp.Or(cmp.Compare(a.family, b.family), a.source.Compare(b.source),
			cmp.Compare(a.coverage, b.coverage), cmp.Compare(a.index, b.index), a.gateway.Compare(b.gateway))
	})
	return slices.Compact(active)
}

// Retain relative order and ties among ordinary defaults. The synthesized
// cost of a split default is only for ICE ranking. Its actual winners are
// already recorded per half, so crossing a /0 metric cannot change them.
func forwardingOrder(routes []Route) []Route {
	view := slices.Clone(routes)
	var previous Route
	var rank uint32
	for i, route := range routes {
		if route.destinationBits != 0 {
			view[i].Metric = 0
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
