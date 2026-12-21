package reachability

import "time"

type checkPurpose uint8

const (
	unchecked checkPurpose = iota
	checkOwnMapping
	checkCapacity
)

type creationHold struct {
	expires time.Time
	// Only a permanent rule at a known location can be rechecked.
	checkAbsent MappingCheck
	checkAfter  time.Time
	firstCheck  checkPurpose
}

// The demand owns cancellation and scheduling. Only the original target
// identifies the evidence a successful read can retire.
type mappingRead struct {
	router routerKey
	target resourceKey
	read   MappingCheck
}

func (h creationHold) canCheck(now time.Time, purpose checkPurpose) bool {
	return h.checkAbsent != nil && !now.Before(h.checkAfter) &&
		(purpose != checkCapacity || h.firstCheck != checkCapacity)
}

// Two reads at most per rule. Capacity pressure can spend only one of
// them, leaving the original endpoint a chance to resolve its own hold.
func (records routerHolds) reserve(router routerKey, target resourceKey, purpose checkPurpose) mappingRead {
	hold := records[target]
	check := mappingRead{router: router, target: target, read: hold.checkAbsent}
	if hold.firstCheck == unchecked {
		hold.firstCheck = purpose
	} else {
		hold.checkAbsent = nil
	}
	records[target] = hold
	return check
}

func (a *Authority) nextCheck(key resourceKey, r *resource, now time.Time, history *historyPass) mappingRead {
	if r.gateway != nil || now.Before(r.creation.startAt) {
		return mappingRead{}
	}
	for router, records := range a.holds {
		if records[key].canCheck(now, checkOwnMapping) && r.recoveryFor(router.addr).reserveCheck(now) {
			return records.reserve(router, key, checkOwnMapping)
		}
	}
	return history.next(a, key, r, now)
}

// All workers waiting on one saturated route share one read per pass.
// Charge participants even if the first worker has already finished, so
// concurrent downloads cannot multiply the limit on later heartbeats.
type historyPass struct {
	checked map[routerKey]bool
}

func (p *historyPass) next(a *Authority, key resourceKey, r *resource, now time.Time) mappingRead {
	for router, records := range a.holds {
		if !records.saturated() || !router.onRoute(key) || !router.addr.IsValid() {
			continue
		}
		if _, held := records[key]; held || !r.creation.waitingFor(router.addr) {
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
		check := records.reserveHistory(router, a.resources, now)
		p.checked[router] = check.read != nil
		if check.read != nil {
			budget.historyChecks++
			return check
		}
	}
	return mappingRead{}
}

func (records routerHolds) reserveHistory(router routerKey, active map[resourceKey]*resource, now time.Time) mappingRead {
	for target, hold := range records {
		// A live resource (including a grace-period handoff) owns its
		// own recovery and may already be verifying this exact rule.
		if active[target] == nil && hold.canCheck(now, checkCapacity) {
			return records.reserve(router, target, checkCapacity)
		}
	}
	return mappingRead{}
}

// Like a gateway step, a readback runs outside the authority lock under
// the demand's cancellation and timeout. Only the next pass can write.
func (a *Authority) finishMappingCheck(key resourceKey, r *resource, check mappingRead, absent bool, err error) bool {
	a.mu.Lock()
	r.cancel = nil
	if r.refreshPending {
		r.creation.reset()
		r.refreshPending = false
	}
	event := Event{Kind: "lease-mapping-present", Endpoint: check.target.endpoint, Scope: check.target.scope, GatewayID: check.router.addr.String(), Error: err}
	switch {
	case err != nil:
		event.Kind = "lease-mapping-check-failed"
	case absent:
		delete(a.holds[check.router], check.target)
		event.Kind = "lease-mapping-absent"
	}
	now := a.config.Now()
	next, _ := a.operationDue(key, r, now)
	pending := next.gateway != nil && !a.closed && a.needed(key, now, false)
	a.mu.Unlock()
	a.emit(event)
	return pending
}
