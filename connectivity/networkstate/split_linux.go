//go:build linux

package networkstate

import (
	"net/netip"
	"slices"
)

type linuxSplitMetrics struct {
	coverage, tied routeCoverage
	lower, upper   uint32
}

func (m *linuxSplitMetrics) record(half routeCoverage, metric uint32) {
	best := &m.lower
	if half == upperHalf {
		best = &m.upper
	}
	if m.coverage&half == 0 || metric < *best {
		*best = metric
		m.tied &^= half
	} else if metric == *best {
		m.tied |= half
	}
	m.coverage |= half
}

type linuxSplitScope struct {
	family int
	source netip.Prefix
}

type linuxNextHop struct {
	index   int
	gateway netip.Addr
}

// Only identical next hops can jointly establish a default. A single half
// can still win traffic and must participate in the forwarding decision.
type linuxSplitCollector map[linuxSplitScope]linuxSplitHops
type linuxSplitHops map[linuxNextHop]linuxSplitMetrics

func (c *linuxSplitCollector) add(route Route, half routeCoverage) {
	if *c == nil {
		*c = make(linuxSplitCollector)
	}
	scope := linuxSplitScope{route.Family, route.Source}
	hops := (*c)[scope]
	if hops == nil {
		hops = make(linuxSplitHops)
		(*c)[scope] = hops
	}
	hop := linuxNextHop{route.InterfaceIndex, route.Gateway}
	metrics := hops[hop]
	metrics.record(half, route.Metric)
	hops[hop] = metrics
}

// Aggregate only after duplicate rows for each hop have been collapsed.
func (hops linuxSplitHops) best() linuxSplitMetrics {
	var best linuxSplitMetrics
	for _, m := range hops {
		if m.coverage&lowerHalf != 0 {
			best.record(lowerHalf, m.lower)
		}
		if m.coverage&upperHalf != 0 {
			best.record(upperHalf, m.upper)
		}
	}
	return best
}

func (m linuxSplitMetrics) winningHalves(best linuxSplitMetrics) routeCoverage {
	var won routeCoverage
	if m.coverage&lowerHalf != 0 && m.lower == best.lower {
		won |= lowerHalf
	}
	if m.coverage&upperHalf != 0 && m.upper == best.upper {
		won |= upperHalf
	}
	return won
}

func (c linuxSplitCollector) resolve(state *State) {
	var pairs []Route
	for scope, hops := range c {
		best := hops.best()
		fallback := scope.implicitExit(state.Routes, hops)
		for hop, m := range hops {
			won := m.winningHalves(best)
			if hop == fallback && won == splitDefault && best.tied == 0 {
				continue
			}
			// A lone half on the fallback only adds information in a tie.
			// A competing full pair needs its own ICE cost even on that link.
			if hop == fallback && m.coverage != splitDefault {
				won &= best.tied
			}
			if won != 0 {
				state.redirects = append(state.redirects, routeRedirect{
					family: scope.family, source: scope.source, coverage: won,
					index: hop.index, gateway: hop.gateway,
				})
			}
			if m.coverage != splitDefault {
				continue
			}
			// ICE ranks a whole link. Its conservative metric cannot tell
			// which next hop actually won either destination half.
			pairs = append(pairs, Route{
				Family: scope.family, Source: scope.source, InterfaceIndex: hop.index, Gateway: hop.gateway,
				Metric: max(m.lower, m.upper), destinationBits: 1,
			})
		}
	}
	if len(pairs) == 0 {
		return
	}
	// Source-specific pairs compete with /0 only when binding local addresses.
	state.Routes = slices.DeleteFunc(state.Routes, func(r Route) bool {
		return slices.ContainsFunc(pairs, func(pair Route) bool {
			return !pair.Source.IsValid() && r.Family == pair.Family && r.InterfaceIndex == pair.InterfaceIndex
		})
	})
	state.Routes = append(state.Routes, pairs...)
}

// Only a unique, unambiguous /0 can supply the same implicit exit across
// the entire source scope. A pair on the same link via a different router
// supersedes that /0 and would otherwise hide its next hop from the plan.
func (scope linuxSplitScope) implicitExit(defaults []Route, hops linuxSplitHops) linuxNextHop {
	var best Route
	tied := false
	for _, route := range defaults {
		if route.Family != scope.family {
			continue
		}
		if route.Source != scope.source {
			return linuxNextHop{}
		}
		switch {
		case best.InterfaceIndex == 0 || route.Metric < best.Metric:
			best, tied = route, false
		case route.Metric == best.Metric && route != best:
			tied = true
		}
	}
	if tied {
		return linuxNextHop{}
	}
	for hop, m := range hops {
		if m.coverage == splitDefault && hop.index == best.InterfaceIndex && hop.gateway != best.Gateway {
			return linuxNextHop{}
		}
	}
	return linuxNextHop{best.InterfaceIndex, best.Gateway}
}
