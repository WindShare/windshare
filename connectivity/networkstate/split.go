package networkstate

import "net/netip"

// Only halves with identical selectors and next hops grant a default router.
type splitKey struct {
	family int
	source netip.Prefix
	hop    routeHop
}

func (r Route) splitKey() splitKey { return splitKey{r.Family, r.Source, r.hop()} }

type splitMetrics struct {
	coverage     routeCoverage
	lower, upper uint32
}

func (m *splitMetrics) record(half routeCoverage, metric uint32) {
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

// Keep per-router grants independent of link-wide coverage. Unpaired
// halves still participate in forwarding and candidate selection.
func (t mainTable) candidateDefaults() []Route {
	if len(t.lower) == 0 || len(t.upper) == 0 {
		return t.defaults
	}
	byHop := make(map[splitKey]splitMetrics)
	// Different next hops may displace a /0 for the whole interface
	// without forming a candidate pair, even before it has an address.
	unscoped := make(map[routeLink]routeCoverage)
	record := func(routes []Route, half routeCoverage) {
		for _, r := range routes {
			if !r.Source.IsValid() {
				unscoped[r.link()] |= half
			}
			key := r.splitKey()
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

// Rank each source by its best halves on this link, even when a more
// expensive router can cover both halves on its own.
func (t mainTable) additionalUplinks(addresses []Address) []Route {
	if len(t.lower) == 0 || len(t.upper) == 0 {
		return nil
	}
	var uplinks []Route
	for _, a := range addresses {
		if !a.IP.IsGlobalUnicast() {
			continue
		}
		lower, hasLower := bestLocalHalf(t.lower, a)
		upper, hasUpper := bestLocalHalf(t.upper, a)
		// A matching pair already carries this cost in candidateDefaults.
		if !hasLower || !hasUpper || lower.splitKey() == upper.splitKey() {
			continue
		}
		uplinks = append(uplinks, Route{
			Family: lower.Family, InterfaceIndex: a.InterfaceIndex, Source: netip.PrefixFrom(a.IP, a.IP.BitLen()),
			Metric: max(lower.Metric, upper.Metric), destinationBits: 1,
		})
	}
	return uplinks
}

func bestLocalHalf(routes []Route, a Address) (Route, bool) {
	var best Route
	for _, r := range routes {
		if !r.AppliesTo(a.InterfaceIndex, a.IP) {
			continue
		}
		order := r.specificity().compare(best.specificity())
		// Break cost ties consistently so route dump order cannot change pair identity.
		if best.InterfaceIndex == 0 || order > 0 || order == 0 && compareRoutes(r, best) < 0 {
			best = r
		}
	}
	return best, best.InterfaceIndex != 0
}
