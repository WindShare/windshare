package reachability

import (
	"net/netip"
	"time"
)

// An unresolved rule gets one read and one more on a later resource.
const maxChecksPerMapping = 2

type creationHold struct {
	expires time.Time
	// Only a permanent rule at a known location can be rechecked.
	checkAbsent MappingCheck
	checkAfter  time.Time
	checks      uint8
}

// A confirmed absence clears the hold, but a failed replacement can install
// another permanent rule. Charge the resource as well so that cycle cannot
// repeat on the same router until a lease succeeds or the resource is released.
func (holds creationHolds) nextCheck(key resourceKey, r *resource, now time.Time) (netip.Addr, MappingCheck) {
	if r.gateway != nil || now.Before(r.creation.startAt) {
		return netip.Addr{}, nil
	}
	for router, records := range holds {
		hold := records[key]
		if hold.checkAbsent == nil || now.Before(hold.checkAfter) || r.checkedRouters[router.addr] {
			continue
		}
		if r.checkedRouters == nil {
			r.checkedRouters = make(map[netip.Addr]bool)
		}
		r.checkedRouters[router.addr] = true
		check := hold.checkAbsent
		hold.checks++
		if hold.checks == maxChecksPerMapping {
			hold.checkAbsent = nil
		}
		records[key] = hold
		return router.addr, check
	}
	return netip.Addr{}, nil
}

// Like a gateway step, a readback runs outside the authority lock under
// the demand's cancellation and timeout. Only the next pass can write.
func (a *Authority) finishMappingCheck(key resourceKey, r *resource, addr netip.Addr, absent bool, err error) bool {
	a.mu.Lock()
	r.cancel = nil
	if r.refreshPending {
		r.creation.reset()
		r.refreshPending = false
	}
	event := Event{Kind: "lease-mapping-present", Endpoint: key.endpoint, Scope: key.scope, GatewayID: addr.String(), Error: err}
	switch {
	case err != nil:
		event.Kind = "lease-mapping-check-failed"
	case absent:
		delete(a.holds[key.router(addr)], key)
		event.Kind = "lease-mapping-absent"
	}
	now := a.config.Now()
	next, _ := a.operationDue(key, r, now)
	pending := next.gateway != nil && !a.closed && a.needed(key, now, false)
	a.mu.Unlock()
	a.emit(event)
	return pending
}
