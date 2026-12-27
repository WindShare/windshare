//go:build linux

package networkstate

import (
	"net/netip"
	"slices"
)

// A source selector competes across interfaces for forwarding. Only halves
// with identical selectors and next hops can establish an ICE uplink.
type linuxSplitKey struct {
	source netip.Prefix
	hop    routeHop
}

type linuxSplitMetrics struct {
	coverage     routeCoverage
	lower, upper uint32
}

func (m *linuxSplitMetrics) record(half routeCoverage, metric uint32) {
	best := &m.lower
	if half == upperHalf {
		best = &m.upper
	}
	if m.coverage&half == 0 || metric < *best {
		*best = metric
	}
	m.coverage |= half
}

type linuxMainTable struct {
	defaults []Route
	v4, v6   linuxSelectors
}

// Unscoped /0s need no auxiliary table. Keep more specific rows intact
// until forwarding and link eligibility have each been resolved.
type linuxSelectors struct {
	lower, upper []Route
}

func (s linuxSelectors) empty() bool { return len(s.lower) == 0 && len(s.upper) == 0 }

func (t *linuxMainTable) add(route Route, coverage routeCoverage) {
	if coverage == defaultPrefix {
		t.defaults = append(t.defaults, route)
		if !route.Source.IsValid() {
			return
		}
	} else {
		route.destinationBits = 1
	}
	s := &t.v4
	if route.Family == 6 {
		s = &t.v6
	}
	if coverage != upperHalf {
		s.lower = append(s.lower, route)
	}
	if coverage != lowerHalf {
		s.upper = append(s.upper, route)
	}
}

func (t *linuxMainTable) resolve(addresses []Address) ([]Route, mainExits) {
	if t.v4.empty() && t.v6.empty() {
		return t.defaults, mainExits{}
	}
	exits := mainExits{
		v4: t.v4.exits(4, t.defaults, addresses),
		v6: t.v6.exits(6, t.defaults, addresses),
	}
	pairs := t.v4.appendPairs(nil, 4)
	pairs = t.v6.appendPairs(pairs, 6)
	// Source-specific pairs can supersede a default for only some local
	// addresses. Leave those decisions to bindRouteSources.
	if len(pairs) == 0 {
		return t.defaults, exits
	}
	defaults := slices.DeleteFunc(t.defaults, func(r Route) bool {
		return slices.ContainsFunc(pairs, func(pair Route) bool {
			return !pair.Source.IsValid() && r.Family == pair.Family && r.InterfaceIndex == pair.InterfaceIndex
		})
	})
	return append(defaults, pairs...), exits
}

func (s linuxSelectors) appendPairs(pairs []Route, family int) []Route {
	if len(s.lower) == 0 || len(s.upper) == 0 {
		return pairs
	}
	byHop := make(map[linuxSplitKey]linuxSplitMetrics)
	record := func(routes []Route, half routeCoverage) {
		for _, r := range routes {
			if r.destinationBits == 0 {
				continue
			}
			key := linuxSplitKey{r.Source, r.hop()}
			m := byHop[key]
			m.record(half, r.Metric)
			byHop[key] = m
		}
	}
	record(s.lower, lowerHalf)
	record(s.upper, upperHalf)
	for key, m := range byHop {
		if m.coverage == splitDefault {
			// A forwarding tie or an identical /0 never erases a link's
			// own cost for fresh ICE allocations.
			pairs = append(pairs, Route{
				Family: family, Source: key.source, InterfaceIndex: key.hop.index, Gateway: key.hop.gateway,
				Metric: max(m.lower, m.upper), destinationBits: 1,
			})
		}
	}
	return pairs
}

func (s linuxSelectors) exits(family int, defaults []Route, addresses []Address) []routeExit {
	if s.empty() {
		return nil
	}
	for _, r := range defaults {
		if r.Family == family && !r.Source.IsValid() {
			s.lower = append(s.lower, r)
			s.upper = append(s.upper, r)
		}
	}
	exits := resolveHalf(s.lower, lowerHalf, addresses)
	return append(exits, resolveHalf(s.upper, upperHalf, addresses)...)
}

func resolveHalf(routes []Route, half routeCoverage, addresses []Address) []routeExit {
	var exits []routeExit
	// Keep only source exceptions to avoid coupling ordinary forwarding
	// to the lifetime of unrelated local addresses.
	base := winningHops(routes, netip.Addr{})
	for _, hop := range base {
		exits = append(exits, routeExit{half: half, hop: hop})
	}
	if !slices.ContainsFunc(routes, func(r Route) bool { return r.Source.IsValid() }) {
		return exits
	}
	for _, a := range addresses {
		if !slices.ContainsFunc(routes, func(r Route) bool { return r.Source.Contains(a.IP) }) {
			continue
		}
		winners := winningHops(routes, a.IP)
		if slices.Equal(winners, base) {
			continue
		}
		for _, hop := range winners {
			exits = append(exits, routeExit{half: half, source: a.IP, hop: hop})
		}
	}
	return exits
}

func winningHops(routes []Route, source netip.Addr) []routeHop {
	var best Route
	var winners []routeHop
	for _, r := range routes {
		if r.Source.IsValid() && !r.Source.Contains(source) {
			continue
		}
		specificity := r.compareSpecificity(best)
		switch {
		case len(winners) == 0 || specificity > 0 || specificity == 0 && r.Metric < best.Metric:
			best = r
			winners = append(winners[:0], r.hop())
		case specificity == 0 && r.Metric == best.Metric:
			winners = append(winners, r.hop())
		}
	}
	slices.SortFunc(winners, compareHops)
	return slices.Compact(winners)
}
