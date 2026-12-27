//go:build linux

package networkstate

import (
	"net/netip"
	"slices"
)

const (
	secondaryHalf halfPreference = 1 + iota
	sharedHalf
	preferredHalf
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

// OpenVPN def1 and similar redirects leave /0 installed. Only an exact
// next-hop match proves full coverage for a given family and source.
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

// Compare distinct next hops only. A duplicate row in the dump cannot
// introduce a tie, but an unpaired competing prefix can change the exit.
func (hops linuxSplitHops) best() (linuxSplitMetrics, int) {
	var best linuxSplitMetrics
	pairs := 0
	for _, metrics := range hops {
		if metrics.coverage == splitDefault {
			pairs++
		}
		if metrics.coverage&lowerHalf != 0 {
			best.record(lowerHalf, metrics.lower)
		}
		if metrics.coverage&upperHalf != 0 {
			best.record(upperHalf, metrics.upper)
		}
	}
	return best, pairs
}

func halfRank(metric, best uint32, tied bool) halfPreference {
	if metric != best {
		return secondaryHalf
	}
	if tied {
		return sharedHalf
	}
	return preferredHalf
}

func (c linuxSplitCollector) resolve(defaults []Route) []Route {
	if len(c) == 0 {
		return defaults
	}
	var pairs []Route
	for scope, hops := range c {
		best, count := hops.best()
		for hop, metrics := range hops {
			if metrics.coverage != splitDefault {
				continue
			}
			route := Route{Family: scope.family, Source: scope.source, InterfaceIndex: hop.index, Gateway: hop.gateway}
			// ICE needs a conservative rank across both halves. Keep each
			// half's independent preference for network generation changes.
			route.Metric = max(metrics.lower, metrics.upper)
			route.split = splitPreference{
				lower: halfRank(metrics.lower, best.lower, best.tied&lowerHalf != 0),
				upper: halfRank(metrics.upper, best.upper, best.tied&upperHalf != 0),
			}
			if count == 1 && route.split == (splitPreference{preferredHalf, preferredHalf}) && alreadyPreferred(defaults, route) {
				continue
			}
			pairs = append(pairs, route)
		}
	}
	if len(pairs) == 0 {
		return defaults
	}
	// An interface-wide pair supersedes all /0 gateways on that link.
	// Scoped pairs compete only after binding to eligible local addresses.
	defaults = slices.DeleteFunc(defaults, func(r Route) bool {
		return slices.ContainsFunc(pairs, func(pair Route) bool {
			return !pair.Source.IsValid() && r.Family == pair.Family && r.InterfaceIndex == pair.InterfaceIndex
		})
	})
	return append(defaults, pairs...)
}

// A redundant redirect on the current sole best /0 must not retire
// healthy ICE sockets. Equal-cost alternatives make a takeover observable.
func alreadyPreferred(defaults []Route, hop Route) bool {
	var best Route
	tied := false
	for _, route := range defaults {
		if route.Family != hop.Family {
			continue
		}
		if route.Source != hop.Source {
			return false
		}
		switch {
		case best.InterfaceIndex == 0 || route.Metric < best.Metric:
			best, tied = route, false
		case route.Metric == best.Metric && route != best:
			tied = true
		}
	}
	return !tied && hop.InterfaceIndex == best.InterfaceIndex && hop.Gateway == best.Gateway
}
