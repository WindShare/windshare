package reachability

import (
	"log/slog"
	"net/netip"
	"strconv"
)

// GatewayContinuity compares two settled observations without any gateway I/O.
type GatewayContinuity interface {
	PreservesGateway(index int, router netip.Addr) bool
}

// RetainBindings ends a socket's ownership even during idle grace. A later
// demand can have the exact same tuple and generation after a warm rebind.
// Keep the old handle until serialized maintenance can drain its last write.
// The predicate must be pure and must not reenter the authority.
func (a *Authority) RetainBindings(preserves func(Endpoint) bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, d := range a.demands {
		if !preserves(d.Endpoint) {
			delete(a.demands, id)
		}
	}
	for key, r := range a.resources {
		if r.retired || preserves(key.endpoint) {
			continue
		}
		r.retired = true
		if r.cancel != nil {
			r.cancel()
		}
		slog.Debug("gateway_binding_retired", "generation", key.endpoint.Generation,
			"egress", key.endpoint.Egress, "protocol", key.endpoint.Protocol, "in_flight", r.cancel != nil)
		a.signal()
	}
}

// A port is shared by all allocations on the same network. An interface
// number and a private gateway address alone cannot prove that a new link
// is still the old one. Forget disconnected routes before admitting demand.
func (a *Authority) RetainGateways(change GatewayContinuity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retainGatewaysLocked(change)
}

// When there is no continuity evidence, retirement also ends the network.
func (a *Authority) RetireSockets(generation uint64, change GatewayContinuity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.retireLocked(generation)
	a.retainGatewaysLocked(change)
}

func (a *Authority) retainGatewaysLocked(change GatewayContinuity) {
	for key, r := range a.resources {
		if r.cancel != nil && r.portRouter.IsValid() && !key.router(r.portRouter).preservedBy(change) {
			r.portRouter = netip.Addr{}
		}
	}
	for router, records := range a.holds {
		if router.preservedBy(change) {
			continue
		}
		before := len(records)
		for target := range records {
			if target.ExternalPort != 0 {
				delete(records, target)
			}
		}
		if len(records) < before {
			slog.Debug("gateway_conflicts_retired", "egress", router.egress, "gateway", router.addr, "records", before-len(records))
		}
		if len(records) == 0 {
			delete(a.holds, router)
		}
	}
}

func (router routerKey) preservedBy(change GatewayContinuity) bool {
	index, err := strconv.Atoi(router.egress)
	return change != nil && err == nil && change.PreservesGateway(index, router.addr)
}

// All sockets may retire during a partial network change. The old owner
// must still drain its leases asynchronously. Only the remaining port
// evidence and its already-spent read budget belong to the new owner.
func (a *Authority) Successor(config Config) *Authority {
	next := New(config)
	next.writes = a.writes
	a.mu.Lock()
	defer a.mu.Unlock()
	for router, records := range a.holds {
		for target, hold := range records {
			if target.ExternalPort != 0 {
				if next.holds[router] == nil {
					next.holds[router] = make(routerHolds)
				}
				next.holds[router][target] = hold
				delete(records, target)
			}
		}
	}
	return next
}
