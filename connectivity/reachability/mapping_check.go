package reachability

import (
	"net/netip"
	"time"
)

type checkPurpose uint8

const (
	unchecked checkPurpose = iota
	checkOwnMapping
	checkCapacity
)

type creationHold struct {
	// A provisioned server can have several aliases behind one discovery route.
	gatewayRoute netip.Addr
	expires      time.Time
	// Only an exact vacancy check can lift a permanent rule or a port conflict.
	checkAbsent MappingCheck
	checkAfter  time.Time
	firstCheck  checkPurpose
	// A rejection consumes its gateway step while other ports stay usable.
	// Remember exactly which candidate can benefit from confirmed vacancy.
	rejectedBy *gatewayCandidate
}

// The demand owns cancellation and scheduling. Only the original target
// identifies the evidence a successful read can retire.
type mappingRead struct {
	router  routerKey
	target  holdKey
	read    MappingCheck
	purpose checkPurpose
}

func (h creationHold) canCheck(now time.Time, purpose checkPurpose) bool {
	return h.checkAbsent != nil && !now.Before(h.checkAfter) &&
		(purpose != checkCapacity || h.firstCheck != checkCapacity)
}

// Two reads at most per rule. Capacity pressure can spend only one of
// them, leaving the original endpoint a chance to resolve its own hold.
func (records routerHolds) reserve(router routerKey, target holdKey, purpose checkPurpose) mappingRead {
	hold := records[target]
	check := mappingRead{router: router, target: target, read: hold.checkAbsent, purpose: purpose}
	if hold.firstCheck == unchecked {
		hold.firstCheck = purpose
	} else {
		hold.checkAbsent = nil
	}
	records[target] = hold
	return check
}

func (a *Authority) nextCheck(key resourceKey, r *resource, now time.Time, history *historyPass) mappingRead {
	if r.term != nil || now.Before(r.creation.startAt) {
		return mappingRead{}
	}
	for router, records := range a.holds {
		if !router.onRoute(key) {
			continue
		}
		blocked := records.blocked(key)
		for target, hold := range records {
			// Spend the shared check on a disputed mapping before a rejected
			// port that cannot restore access to the router on its own.
			if blocked && hold.rejectedBy != nil {
				continue
			}
			if !target.affects(key) || !hold.canCheck(now, checkOwnMapping) || !r.recoveryFor(router.addr).reserveCheck(now) {
				continue
			}
			if target.ExternalPort != 0 {
				a.shareConflictCheck(router, target)
			}
			return records.reserve(router, target, checkOwnMapping)
		}
	}
	return history.next(a, key, r, now)
}

// The same external port can be requested by several local listeners. Charge
// them together under the authority lock before any worker can send the read.
func (a *Authority) shareConflictCheck(router routerKey, target holdKey) {
	for key, waiting := range a.resources {
		if router.onRoute(key) && target.affects(key) && waiting.term == nil {
			waiting.recoveryFor(router.addr).checkedMapping = true
		}
	}
}

// All workers waiting on one saturated route share one read per pass.
// Charge participants even if the first worker has already finished, so
// concurrent downloads cannot multiply the limit on later heartbeats.
type historyPass struct {
	checked map[routerKey]bool
}

func (p *historyPass) next(a *Authority, key resourceKey, r *resource, now time.Time) mappingRead {
	for router, records := range a.holds {
		if !router.onRoute(key) || !router.addr.IsValid() || !records.saturated(key) {
			continue
		}
		if records.blocked(key) || !r.creation.waitingFor(router.addr) {
			continue
		}
		budget := r.recoveryFor(router.addr)
		if !budget.canCheckHistory(now) {
			continue
		}
		if checked, seen := p.checked[router]; seen {
			if checked {
				budget.historyChecks++
			}
			continue
		}
		// Cache a miss too. A full set of recent or unlocatable writes
		// should cost one search across the pass, even at peak demand.
		if p.checked == nil {
			p.checked = make(map[routerKey]bool)
		}
		check := records.reserveHistory(router, key, a.resources, now)
		p.checked[router] = check.read != nil
		if check.read != nil {
			budget.historyChecks++
			return check
		}
	}
	return mappingRead{}
}

func (records routerHolds) reserveHistory(router routerKey, key resourceKey, active map[resourceKey]*resource, now time.Time) mappingRead {
	for target, hold := range records {
		// A live resource (including a grace-period handoff) owns its
		// own recovery and may already be verifying this exact rule.
		if target.sharesHistory(key) && hold.canCheck(now, checkCapacity) && !target.inUse(router, active) {
			return records.reserve(router, target, checkCapacity)
		}
	}
	return mappingRead{}
}

func (target holdKey) inUse(router routerKey, active map[resourceKey]*resource) bool {
	if target.ExternalPort == 0 {
		return active[target.resourceKey] != nil
	}
	for key := range active {
		if router.onRoute(key) && target.affects(key) {
			return true
		}
	}
	return false
}

// Like a gateway step, a readback runs outside the authority lock under
// the demand's cancellation and timeout. Only the next pass can write.
func (a *Authority) finishMappingCheck(key resourceKey, r *resource, check mappingRead, absent bool, err error) bool {
	a.mu.Lock()
	r.cancel = nil
	r.restarts = nil
	if r.retired {
		a.mu.Unlock()
		return false
	}
	event := Event{Kind: "lease-mapping-present", Endpoint: check.target.endpoint, Scope: check.target.scope, GatewayID: check.router.addr.String(), ExternalPort: check.target.ExternalPort, Error: err}
	switch {
	case err != nil:
		event.Kind = "lease-mapping-check-failed"
	case absent:
		gateway := a.holds[check.router][check.target].rejectedBy
		delete(a.holds[check.router], check.target)
		if gateway != nil && check.purpose == checkOwnMapping {
			for other, waiting := range a.resources {
				if check.router.onRoute(other) && check.target.affects(other) && waiting.term == nil {
					waiting.creation.reopenPort(gateway, check.target.ServiceID)
				}
			}
		}
		event.Kind = "lease-mapping-absent"
	}
	now := a.config.Now()
	var next creationTarget
	if !a.closed && a.needed(key, now, false) {
		next, _ = a.operationDue(key, r, now)
	}
	a.mu.Unlock()
	a.emit(event)
	return next.gateway != nil
}
