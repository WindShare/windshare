//go:build linux

package networkstate

import "net/netip"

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

// Only complete pairs can add an uplink. Unpaired halves already took
// part in both forwarding and same-link coverage during resolution.
func (t mainTable) candidateDefaults() []Route {
	if len(t.lower) == 0 || len(t.upper) == 0 {
		return t.defaults
	}
	byHop := make(map[linuxSplitKey]linuxSplitMetrics)
	// Different next hops may displace a /0 for the whole interface
	// without forming a candidate pair, even before it has an address.
	unscoped := make(map[routeLink]routeCoverage)
	record := func(routes []Route, half routeCoverage) {
		for _, r := range routes {
			if !r.Source.IsValid() {
				unscoped[r.link()] |= half
			}
			key := linuxSplitKey{r.Family, r.Source, r.hop()}
			m := byHop[key]
			m.record(half, r.Metric)
			byHop[key] = m
		}
	}
	record(t.lower, lowerHalf)
	record(t.upper, upperHalf)
	var candidates []Route
	for key, m := range byHop {
		if m.coverage == splitDefault {
			// A forwarding tie never erases a link's own cost for fresh ICE allocations.
			candidates = append(candidates, Route{
				Family: key.family, Source: key.source, InterfaceIndex: key.hop.index, Gateway: key.hop.gateway,
				Metric: max(m.lower, m.upper), destinationBits: 1,
			})
		}
	}
	for _, r := range t.defaults {
		if unscoped[r.link()] != splitDefault {
			candidates = append(candidates, r)
		}
	}
	return candidates
}
