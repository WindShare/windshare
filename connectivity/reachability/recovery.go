package reachability

import (
	"net/netip"
	"time"
)

const (
	maxMappingRetries     = 4
	maxHistoryChecks      = 2
	initialMappingBackoff = 10 * time.Second
)

// Recovery belongs to one resource and router. Catalog refreshes can replace
// the candidate plan and expired evidence can be pruned without forgiving a
// failed write. A confirmed creation resets failed writes, but only a
// confirmed renewal breaks a cycle of successful installs that never renew.
type mappingRecovery struct {
	unresolvedWrites int
	expiredTerms     int
	retryAt          time.Time
	checkedPermanent bool
	historyChecks    int
}

func (r *resource) recoveryFor(router netip.Addr) *mappingRecovery {
	if r.recovery == nil {
		r.recovery = make(map[netip.Addr]*mappingRecovery)
	}
	if r.recovery[router] == nil {
		r.recovery[router] = &mappingRecovery{}
	}
	return r.recovery[router]
}

// Catalog changes can expose a previously failing router through another
// address. All aliases share a single charge and the strictest prior budget.
func (r *resource) groupRecovery(group RouterGroup) *mappingRecovery {
	budget := r.recoveryFor(group[0].Unmap())
	for _, addr := range group[1:] {
		if previous := r.recovery[addr.Unmap()]; previous != nil && previous != budget {
			budget.unresolvedWrites = max(budget.unresolvedWrites, previous.unresolvedWrites)
			budget.expiredTerms = max(budget.expiredTerms, previous.expiredTerms)
			budget.historyChecks = max(budget.historyChecks, previous.historyChecks)
			budget.checkedPermanent = budget.checkedPermanent || previous.checkedPermanent
		}
		r.recovery[addr.Unmap()] = budget
	}
	return budget
}

// A grant from an independent fallback cannot replenish a failing router.
// Use the same set of aliases that identified the server during selection.
func (r *resource) restoreRecovery(group RouterGroup) {
	for _, addr := range group {
		delete(r.recovery, addr.Unmap())
	}
}

func (r *resource) restoreCreation(group RouterGroup) {
	var expired int
	for _, addr := range group {
		if b := r.recovery[addr.Unmap()]; b != nil {
			expired = max(expired, b.expiredTerms)
		}
	}
	r.restoreRecovery(group)
	if expired > 0 {
		r.groupRecovery(group).expiredTerms = expired
	}
}

func (b *mappingRecovery) exhausted() bool {
	return b.unresolvedWrites > maxMappingRetries || b.expiredTerms > maxMappingRetries
}

func (b *mappingRecovery) blocked(now time.Time) bool {
	return b.exhausted() || now.Before(b.retryAt)
}

// The first retry can run as soon as the previous rule is gone. Spread
// subsequent chances across a transient outage even on short-lived rules.
// The evidence hold remains an independent lower bound on every write.
func (b *mappingRecovery) recordFailure(now time.Time) time.Duration {
	b.unresolvedWrites++
	if b.unresolvedWrites == 1 || b.exhausted() {
		return 0
	}
	delay := initialMappingBackoff << (b.unresolvedWrites - 2)
	b.retryAt = now.Add(delay)
	return delay
}

// A capacity read is useful only if releasing a slot can unblock this
// resource. It never consumes the resource's own permanent-rule read.
func (b *mappingRecovery) canCheckHistory(now time.Time) bool {
	return !b.blocked(now) && b.historyChecks < maxHistoryChecks
}

func (b *mappingRecovery) reserveCheck(now time.Time) bool {
	if b.checkedPermanent || b.blocked(now) {
		return false
	}
	b.checkedPermanent = true
	return true
}
