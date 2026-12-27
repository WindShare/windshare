//go:build linux

package networkstate

import (
	"net/netip"
	"slices"
)

// Only halves with identical selectors and next hops establish an ICE uplink.
type linuxSplitKey struct {
	family int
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

func (t *mainTable) add(route Route, coverage routeCoverage) {
	switch coverage {
	case defaultPrefix:
		t.defaults = append(t.defaults, route)
	case lowerHalf:
		t.lower = append(t.lower, route)
	case upperHalf:
		t.upper = append(t.upper, route)
	}
}

// A source-specific pair may supersede a default for just some local
// addresses. Leave those decisions to bindRouteSources.
func (t mainTable) candidateDefaults() []Route {
	if len(t.lower) == 0 || len(t.upper) == 0 {
		return t.defaults
	}
	byHop := make(map[linuxSplitKey]linuxSplitMetrics)
	record := func(routes []Route, half routeCoverage) {
		for _, r := range routes {
			key := linuxSplitKey{r.Family, r.Source, r.hop()}
			m := byHop[key]
			m.record(half, r.Metric)
			byHop[key] = m
		}
	}
	record(t.lower, lowerHalf)
	record(t.upper, upperHalf)
	var pairs []Route
	for key, m := range byHop {
		if m.coverage == splitDefault {
			// A forwarding tie never erases a link's own cost for fresh ICE allocations.
			pairs = append(pairs, Route{
				Family: key.family, Source: key.source, InterfaceIndex: key.hop.index, Gateway: key.hop.gateway,
				Metric: max(m.lower, m.upper), destinationBits: 1,
			})
		}
	}
	if len(pairs) == 0 {
		return t.defaults
	}
	candidates := pairs
	for _, r := range t.defaults {
		if !slices.ContainsFunc(pairs, func(pair Route) bool {
			return !pair.Source.IsValid() && r.Family == pair.Family && r.InterfaceIndex == pair.InterfaceIndex
		}) {
			candidates = append(candidates, r)
		}
	}
	return candidates
}
