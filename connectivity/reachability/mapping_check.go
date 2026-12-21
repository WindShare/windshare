package reachability

import (
	"net/netip"
	"time"
)

type creationHold struct {
	expires time.Time
	// Only a permanent rule at a known location can be rechecked.
	checkAbsent MappingCheck
	checkAfter  time.Time
	checkedAt   time.Time
}

// Allow one read at the point a blind retry would have happened. Reserve
// one more for a later demand after the original resource was released.
// Neither maintenance ticks nor discovery refreshes replenish this budget.
func (holds creationHolds) nextCheck(key resourceKey, r *resource, now time.Time) (netip.Addr, MappingCheck) {
	if r.gateway != nil || now.Before(r.creation.startAt) {
		return netip.Addr{}, nil
	}
	for router, records := range holds {
		hold := records[key]
		if hold.checkAbsent == nil || now.Before(hold.checkAfter) {
			continue
		}
		check := hold.checkAbsent
		switch {
		case hold.checkedAt.IsZero():
			hold.checkedAt = now
		case r.creation.startAt.After(hold.checkedAt):
			hold.checkAbsent = nil
		default:
			continue
		}
		records[key] = hold
		return router, check
	}
	return netip.Addr{}, nil
}

// Like a gateway step, a readback runs outside the authority lock under
// the demand's cancellation and timeout. Only the next pass can write.
func (a *Authority) finishMappingCheck(key resourceKey, r *resource, router netip.Addr, absent bool, err error) bool {
	a.mu.Lock()
	r.cancel = nil
	if r.refreshPending {
		r.creation.reset()
		r.refreshPending = false
	}
	event := Event{Kind: "lease-mapping-present", Endpoint: key.endpoint, Scope: key.scope, GatewayID: router.String(), Error: err}
	switch {
	case err != nil:
		event.Kind = "lease-mapping-check-failed"
	case absent:
		delete(a.holds[router], key)
		event.Kind = "lease-mapping-absent"
	}
	now := a.config.Now()
	next, _ := a.operationDue(key, r, now)
	pending := next.gateway != nil && !a.closed && a.needed(key, now, false)
	a.mu.Unlock()
	a.emit(event)
	return pending
}
