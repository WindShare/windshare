package relayplan

import (
	"hash/fnv"
	"slices"
	"sort"
	"strconv"
	"time"
)

const (
	BulkCapacityThresholdMbps uint32 = 50
	DurationBucket                   = 100 * time.Millisecond
)

type selectionOrder struct {
	facts          map[string]Observation
	communitySeeds []string
	seedPrefix     string
	coldPrefix     string
	now            time.Time
}

func newSelectionOrder(input Input) selectionOrder {
	order := selectionOrder{facts: make(map[string]Observation), now: input.Now, communitySeeds: input.CommunitySeeds}
	if input.SelectionSeed != "" {
		order.seedPrefix = input.SelectionSeed + "|" + input.NetworkGeneration + "|"
		order.coldPrefix = order.seedPrefix + strconv.FormatUint(input.ShareSequence, 10) + "|"
	}
	for _, fact := range input.Observations {
		if fact.NetworkGeneration != input.NetworkGeneration || fact.At.After(input.Now) || fact.ExpiredAt(input.Now) {
			continue
		}
		if previous, ok := order.facts[fact.Identity]; !ok || fact.At.After(previous.At) {
			order.facts[fact.Identity] = fact.ActiveAt(input.Now)
		}
	}
	return order
}

func (o selectionOrder) applyHistory(candidate *Candidate) Observation {
	candidate.history = unmeasured
	candidate.ObservedDuration = 0
	fact, measured := o.facts[candidate.Identity]
	if measured && fact.hasRecentHistory(o.now) {
		candidate.history = recentlyFailed
		if fact.Admitted {
			candidate.history = recentlyAdmitted
			candidate.ObservedDuration = max(fact.Duration, 0)
		}
	}
	return fact
}

func (o selectionOrder) tieBreak(a, b Candidate) bool {
	if o.seedPrefix != "" {
		hash := func(identity string) uint32 {
			h := fnv.New32a()
			_, _ = h.Write([]byte(o.seedPrefix + identity))
			return h.Sum32()
		}
		if l, r := hash(a.Identity), hash(b.Identity); l != r {
			return l < r
		}
	}
	return a.Identity < b.Identity
}

func (o selectionOrder) less(a, b Candidate) bool {
	if a.history != b.history {
		return a.history > b.history
	}
	if a.Canary != b.Canary {
		return !a.Canary
	}
	if l, r := a.CapacityMbps >= BulkCapacityThresholdMbps, b.CapacityMbps >= BulkCapacityThresholdMbps; l != r {
		return l
	}
	if a.history == recentlyAdmitted {
		if l, r := max(a.ObservedDuration, 0)/DurationBucket, max(b.ObservedDuration, 0)/DurationBucket; l != r {
			return l < r
		}
	}
	if a.CapacityMbps != b.CapacityMbps {
		return a.CapacityMbps > b.CapacityMbps
	}
	return o.tieBreak(a, b)
}

// RetryPriority orders eligible routes without turning a local backoff into
// a server restriction. Preserve wave order for immediately dialable routes.
type RetryPriority struct {
	At     time.Time
	Source Source
}

func (a RetryPriority) Compare(b RetryPriority) int {
	if cmp := a.At.Compare(b.At); cmp != 0 || a.At.IsZero() {
		return cmp
	}
	if a.Source == Official && b.Source == Community {
		return -1
	}
	if a.Source == Community && b.Source == Official {
		return 1
	}
	return 0
}

func compareServerRetry(a, b Candidate) int {
	return RetryPriority{a.ServerRetryAt, a.Source}.Compare(RetryPriority{b.ServerRetryAt, b.Source})
}

// A diversity reservation may break a tie within one retry priority. It must
// never displace a dialable fallback in favor of a server that asked us to wait.
func (o selectionOrder) retryPriority(a, b Candidate) int {
	if cmp := compareServerRetry(a, b); cmp != 0 {
		return cmp
	}
	l := o.facts[a.Identity].CooldownReason == CooldownNodeRejected
	r := o.facts[b.Identity].CooldownReason == CooldownNodeRejected
	if l != r {
		if l {
			return 1
		}
		return -1
	}
	return a.CooldownUntil.Compare(b.CooldownUntil)
}

// Fallback can fill every slot with soft-cooled routes, or select a more
// diverse backup on a near tie. Keep the first missed server deadline in
// the same reserve as any other wait, without expanding the active wave.
func (p Plan) missingRetry(groups ...[]Candidate) []Candidate {
	var earliest Candidate
	for _, ranked := range groups {
		i := slices.IndexFunc(ranked, func(c Candidate) bool { return !c.ServerRetryAt.IsZero() })
		if i >= 0 && (earliest.ServerRetryAt.IsZero() || compareServerRetry(ranked[i], earliest) < 0) {
			earliest = ranked[i]
		}
	}
	if earliest.ServerRetryAt.IsZero() {
		return nil
	}
	for _, active := range p.Network {
		if !active.ServerRetryAt.IsZero() && compareServerRetry(active, earliest) <= 0 {
			return nil
		}
	}
	return []Candidate{earliest}
}

// A ready first wave can still receive a longer Retry-After. Keep one bounded
// retry wave behind the dialable alternatives, without admitting cold probes
// or promoting a local health penalty to a server deadline.
func (p *Plan) reserveRetries(directory, peers []Candidate, limit int, order selectionOrder) {
	if len(directory)+len(peers) == 0 {
		return
	}
	var waiting []Candidate
	for _, c := range directory {
		if !c.ServerRetryAt.IsZero() {
			waiting = append(waiting, c)
		} else {
			p.Decision.Filters = append(p.Decision.Filters, Filter{c.URL, "cooldown"})
		}
	}
	var verified []Candidate
	for _, c := range peers {
		if c.Verified && !c.ServerRetryAt.IsZero() {
			verified = append(verified, c)
		} else {
			p.filterCooledCommunity(c)
		}
	}
	if len(waiting)+len(verified) == 0 {
		return
	}
	// Directory routes deferred by a dialable community wave compete for
	// the same reserve. Never append a second budget for a different source.
	previous := len(p.Standby)
	p.Standby = slices.DeleteFunc(p.Standby, func(c Candidate) bool {
		if c.Source != Official || c.ServerRetryAt.IsZero() {
			return false
		}
		waiting = append(waiting, c)
		return true
	})
	// A full dialable reserve still needs the earliest deadline in case every
	// first attempt gets a longer refusal. Keeping its identity costs no probe
	// or link slot, and must never evict an immediately usable standby.
	const earliestRetry = 1
	slots := max(earliestRetry, max(limit, previous)-len(p.Standby))
	slices.SortStableFunc(waiting, compareServerRetry)
	order.rankCooledCommunity(verified)
	p.Standby = append(p.Standby, retryWave(waiting, verified, slots)...)
}

func (o selectionOrder) selectNetwork(plan *Plan, available int, ready, cooled []Candidate) []Candidate {
	sort.Slice(ready, func(i, j int) bool { return o.less(ready[i], ready[j]) })
	o.spreadColdStarts(ready)
	sort.Slice(cooled, func(i, j int) bool {
		if cmp := o.retryPriority(cooled[i], cooled[j]); cmp != 0 {
			return cmp < 0
		}
		return o.less(cooled[i], cooled[j])
	})
	for i := range ready {
		ready[i].planRank = i
	}
	for i := range cooled {
		cooled[i].planRank = len(ready) + i
	}
	target := min(TargetNetworkRegistrations, available)
	var active, canaries []Candidate
	for _, candidate := range ready {
		if candidate.Canary {
			canaries = append(canaries, candidate)
		} else {
			active = append(active, candidate)
		}
	}
	plan.Network = selectReady(active, target, plan.Policy)
	if len(active) > target {
		plan.Standby = append(plan.Standby, activeAlternates(active, plan.Network, target)...)
	}
	switch {
	case len(active) >= target:
		// A separate startup wave can reuse link slots if the active relays all fail.
		plan.Standby = append(plan.Standby, selectReady(canaries, target, plan.Policy)...)
	case len(active) == 0:
		plan.Network = selectReady(canaries, target, plan.Policy)
	case len(canaries) != 0:
		index := BackupIndex(active[0], canaries, plan.Policy)
		plan.Network = append(plan.Network, canaries[index])
	}
	if len(ready) == 0 && len(cooled) > 0 {
		plan.Decision.CooldownFallback = true
		plan.Network = append(plan.Network, cooled[0])
		cooled = cooled[1:]
	}
	if len(plan.Network) > 0 && len(plan.Network) < target && len(cooled) > 0 {
		index := o.cooledBackup(plan.Network[0], cooled, plan.Policy, plan.Decision.CooldownFallback)
		plan.Network = append(plan.Network, cooled[index])
		cooled = slices.Delete(cooled, index, index+1)
	}
	if plan.Decision.CooldownFallback {
		n := min(len(cooled), available-len(plan.Network))
		plan.Network = append(plan.Network, cooled[:n]...)
		return plan.missingRetry(cooled[n:])
	}
	return cooled
}

// Local expiry jitter of less than one retry second does not justify losing
// an independent route. In all-soft fallback those local deadlines do not gate any dial.
const backupExpiryTolerance = time.Second

func (o selectionOrder) cooledBackup(primary Candidate, cooled []Candidate, policy Policy, fallback bool) int {
	if len(cooled) == 1 {
		return 0
	}
	first := cooled[0]
	rejected := o.facts[first.Identity].CooldownReason == CooldownNodeRejected
	return backupIndex(primary, cooled, policy, func(candidate Candidate) bool {
		return candidate.ServerRetryAt.IsZero() == first.ServerRetryAt.IsZero() &&
			(o.facts[candidate.Identity].CooldownReason == CooldownNodeRejected) == rejected &&
			candidate.ServerRetryAt.Sub(first.ServerRetryAt) <= backupExpiryTolerance &&
			(fallback || candidate.CooldownUntil.Sub(first.CooldownUntil) <= backupExpiryTolerance)
	})
}

func selectReady(ready []Candidate, available int, policy Policy) []Candidate {
	if len(ready) <= 1 {
		return ready
	}
	if available == 1 {
		return slices.Clone(ready[:1])
	}
	primary, rest := ready[0], ready[1:]
	backup := BackupIndex(primary, rest, policy)
	selected := []Candidate{primary, rest[backup]}
	rest = slices.Delete(slices.Clone(rest), backup, backup+1)
	if len(selected) < available {
		// Keep exploring an unmeasured endpoint even when known fast ones fill the prefix.
		if index := slices.IndexFunc(rest, func(c Candidate) bool { return c.history == unmeasured }); index >= 0 {
			selected = append(selected, rest[index])
			rest = slices.Delete(rest, index, index+1)
		}
	}
	return append(selected, rest[:min(len(rest), available-len(selected))]...)
}
