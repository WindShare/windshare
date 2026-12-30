package relayplan

import (
	"net/netip"
	"net/url"
	"slices"
	"sort"

	"github.com/windshare/windshare/core/networkendpoint"
)

func activeAlternates(all, selected []Candidate, limit int) []Candidate {
	var rest []Candidate
	for _, c := range all {
		if !slices.ContainsFunc(selected, func(s Candidate) bool { return s.Identity == c.Identity }) {
			rest = append(rest, c)
		}
	}
	var alternatives []Candidate
	for _, slot := range selected {
		i := slices.IndexFunc(rest, func(c Candidate) bool { return c.Zone == slot.Zone })
		if i >= 0 && len(alternatives) < limit {
			alternatives = append(alternatives, rest[i])
			rest = slices.Delete(rest, i, i+1)
		}
	}
	return append(alternatives, rest[:min(len(rest), limit-len(alternatives))]...)
}

// Starting a community check alongside the official pair must not
// let self-reported zone, provider or capacity influence selection of that pair.
func (p *Plan) addCommunity(peers []Candidate, limit int, seen map[string]bool, order selectionOrder) []Candidate {
	named, literal, cooled := classifyCommunity(peers, seen, order)
	if len(named)+len(literal) == 0 {
		remaining := p.addCooledCommunityFallback(cooled, limit, order)
		// A last-resort retry can race an independent lookup, but an empty
		// registration plan still needs bootstrap before the sender can run.
		if len(p.Configured)+len(p.Network) != 0 {
			p.addDiscoverySeeds(order.communitySeeds, seen)
		}
		return remaining
	}
	order.rankCommunity(named)
	order.rankCommunity(literal)
	// A server-requested backoff cannot report an initial handshake failure
	// until its deadline. Keep those routes behind dialable fallback waves.
	var dialable, deferred []Candidate
	for _, c := range p.Network {
		if !c.ServerRetryAt.IsZero() || (p.Decision.CooldownFallback && len(dialable) >= TargetNetworkRegistrations) {
			deferred = append(deferred, c)
		} else {
			dialable = append(dialable, c)
		}
	}
	p.Network = dialable
	if len(p.Network) > 0 && len(named) > 0 && (named[0].Verified || !named[0].ProbeFailed) && len(p.Network) < limit {
		p.Network = append(p.Network, named[0])
		named = named[1:]
	}
	p.appendCommunityWaves(limit, named, literal)
	p.Standby = append(p.Standby, deferred...)
	return cooled
}

func (p *Plan) addDiscoverySeeds(seeds []string, seen map[string]bool) {
	for _, seed := range seeds {
		ep, err := networkendpoint.NormalizeRelay(seed)
		if err == nil && !seen[ep.IdentityURL] {
			seen[ep.IdentityURL] = true
			p.DiscoverySeeds = append(p.DiscoverySeeds, seed)
		}
	}
}

// UncooledCommunityCandidates includes standby peers awaiting verification.
// A last-resort retry must never win discovery just because it was verified earlier.
func (p Plan) UncooledCommunityCandidates() []Candidate {
	return slices.DeleteFunc(p.NetworkCandidates(), func(c Candidate) bool {
		return c.Source != Community || c.cooling()
	})
}

// CommunityStandbySlots bounds the entire reserve, not each notification.
// Cached standbys already have their own registration lifecycle.
func (p Plan) CommunityStandbySlots() int {
	slots := min(TargetNetworkRegistrations, MaximumEndpoints-len(p.Configured))
	for _, c := range p.Standby {
		if c.Source == Community && !c.cooling() {
			slots--
		}
	}
	return max(0, slots)
}

func (c Candidate) cooling() bool {
	return !c.CooldownUntil.IsZero() || !c.ServerRetryAt.IsZero()
}

func classifyCommunity(peers []Candidate, seen map[string]bool, order selectionOrder) (named, literal, cooled []Candidate) {
	for _, c := range peers {
		ep, err := networkendpoint.NormalizeRelay(c.URL)
		if err != nil || seen[ep.IdentityURL] || c.Source != Community {
			continue
		}
		seen[ep.IdentityURL] = true
		c.Identity = ep.IdentityURL
		c = normalizeCommunityCandidate(c, ep.IdentityURL, order)
		if c.cooling() {
			cooled = append(cooled, c)
			continue
		}
		if c.IPLiteral {
			literal = append(literal, c)
		} else {
			named = append(named, c)
		}
	}
	return named, literal, cooled
}

func normalizeCommunityCandidate(c Candidate, identity string, order selectionOrder) Candidate {
	fact := order.applyHistory(&c)
	if c.ProbeFailed && c.history == unmeasured {
		c.history = recentlyFailed
	}
	cooldownUntil := fact.CooldownUntil
	if !c.CooldownUntil.IsZero() && (order.now.IsZero() || c.CooldownUntil.After(order.now)) && c.CooldownUntil.After(cooldownUntil) {
		cooldownUntil = c.CooldownUntil
	}
	c.CooldownUntil, c.ServerRetryAt = cooldownUntil, fact.ServerRetryAt
	host, _ := url.Parse(identity)
	_, err := netip.ParseAddr(host.Hostname())
	c.IPLiteral = err == nil
	// Strip unverified self-reported hints, including capacity: default
	// self-hosted nodes leave public bandwidth uncapped (null), and
	// self-reported rates cannot be trusted to rank community peers.
	c.Alias, c.Zone, c.Operator, c.Provider, c.CapacityMbps = "", "", "", "", 0
	return c
}

func (p *Plan) addCooledCommunityFallback(cooled []Candidate, limit int, order selectionOrder) []Candidate {
	// A local cooldown can yield in fallback. A server deadline cannot, so
	// sleeping directory routes alone are no reason to exclude a peer.
	dialable := func(c Candidate) bool { return c.ServerRetryAt.IsZero() }
	if len(cooled) == 0 || slices.ContainsFunc(p.Configured, dialable) || slices.ContainsFunc(p.Network, dialable) {
		return cooled
	}
	var softNamed, softLiteral, deferred []Candidate
	for _, c := range cooled {
		switch {
		case len(p.Configured)+len(p.Network) > 0 && !c.Verified:
			// Supplementing another source's retry must not consume a cold probe.
			p.filterCooledCommunity(c)
		case !c.ServerRetryAt.IsZero():
			deferred = append(deferred, c)
		case c.IPLiteral:
			softLiteral = append(softLiteral, c)
		default:
			softNamed = append(softNamed, c)
		}
	}
	if len(softNamed)+len(softLiteral)+len(deferred) == 0 {
		return nil
	}
	p.Decision.CooldownFallback = true
	order.rankCooledCommunity(softNamed)
	order.rankCooledCommunity(softLiteral)
	order.rankCooledCommunity(deferred)
	if len(p.Network) > 0 {
		directory := p.Network
		p.Network = retryWave(directory, slices.Concat(softNamed, softLiteral, deferred), limit)
		// An immediately usable peer may displace the only directory retry.
		p.Standby = append(p.Standby, p.missingRetry(directory, deferred)...)
		return nil
	}
	// Keep server-requested backoffs behind immediately dialable soft-cooled
	// waves so a sleeping Retry-After cannot stall an active fallback wave.
	p.appendCommunityWaves(limit, softNamed, softLiteral, deferred)
	return nil
}

// Deferred routes yield immediately to standby waves. Give independent retry
// timers a single bounded wave so a later batch cannot retire the earliest one.
func retryWave(directory, peers []Candidate, limit int) []Candidate {
	peers = peers[:min(len(peers), TargetNetworkRegistrations)]
	width := min(limit, len(directory)+len(peers))
	wave := make([]Candidate, 0, width)
	for range width {
		// Preserve each source's ranking, including directory diversity on near ties.
		if len(directory) == 0 || len(peers) > 0 && compareServerRetry(peers[0], directory[0]) < 0 {
			wave = append(wave, peers[0])
			peers = peers[1:]
		} else {
			wave = append(wave, directory[0])
			directory = directory[1:]
		}
	}
	return wave
}

func (p *Plan) filterCooledCommunity(cooled ...Candidate) {
	for _, c := range cooled {
		p.Decision.Filters = append(p.Decision.Filters, Filter{c.URL, "community_cooldown"})
	}
}

func (p *Plan) appendCommunityWaves(limit int, waves ...[]Candidate) {
	width := min(TargetNetworkRegistrations, limit)
	var reserve []Candidate
	for _, group := range waves {
		if len(group) == 0 {
			continue
		}
		n := min(len(group), width)
		if len(p.Network) > 0 {
			p.Standby = append(p.Standby, group[:n]...)
			continue
		}
		p.Network = slices.Clone(group[:n])
		// Each address class keeps its original probe budget. Only the
		// verified prefix of the initial class can supply extra routes.
		if group[0].cooling() {
			continue
		}
		reserve = group[n:min(n+width, len(group))]
		if cold := slices.IndexFunc(reserve, func(c Candidate) bool { return !c.Verified }); cold >= 0 {
			reserve = reserve[:cold]
		}
	}
	// Verification cannot predict registration latency. The original IP
	// fallback must have first claim on slots even when reserves are warm.
	p.Standby = append(p.Standby, reserve...)
}

func (order selectionOrder) communityLess(a, b Candidate) bool {
	if a.Verified != b.Verified {
		return a.Verified
	}
	if a.history != b.history {
		return a.history > b.history
	}
	if a.history == recentlyAdmitted {
		if l, r := max(a.ObservedDuration, 0)/DurationBucket, max(b.ObservedDuration, 0)/DurationBucket; l != r {
			return l < r
		}
	}
	// A direct seed can also advertise many unmeasured peers. Preserve its
	// chance to verify within the bounded probe budget, never its authority.
	if !a.Verified && a.history == unmeasured {
		left, right := slices.Contains(order.communitySeeds, a.URL), slices.Contains(order.communitySeeds, b.URL)
		if left != right {
			return left
		}
	}
	return order.tieBreak(a, b)
}

func (order selectionOrder) rankCommunity(group []Candidate) {
	sort.SliceStable(group, func(i, j int) bool {
		return order.communityLess(group[i], group[j])
	})
	// Prefer independent routes among otherwise equivalent choices. A
	// different site must not outrank a better handshake or a verified peer.
	seen := make(map[string]bool)
	for i := 0; i < len(group) && i < MaximumNetworkCandidates; i++ {
		c := group[i]
		if !c.Verified {
			break
		}
		if c.FailureDomain == "" {
			continue
		}
		if seen[c.FailureDomain] {
			for j := i + 1; j < len(group); j++ {
				other := group[j]
				if other.Verified != c.Verified || other.history != c.history ||
					other.ObservedDuration/DurationBucket != c.ObservedDuration/DurationBucket {
					break
				}
				if other.FailureDomain != "" && !seen[other.FailureDomain] {
					copy(group[i+1:j+1], group[i:j])
					group[i] = other
					break
				}
			}
		}
		seen[group[i].FailureDomain] = true
	}
}

func (order selectionOrder) rankCooledCommunity(group []Candidate) {
	sort.SliceStable(group, func(i, j int) bool {
		if cmp := order.retryPriority(group[i], group[j]); cmp != 0 {
			return cmp < 0
		}
		if group[i].IPLiteral != group[j].IPLiteral {
			return !group[i].IPLiteral
		}
		return order.communityLess(group[i], group[j])
	})
}
