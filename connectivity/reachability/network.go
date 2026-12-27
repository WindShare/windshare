package reachability

import (
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"sync"
)

// A successor can admit work while the previous authority is still revoking
// leases. One state lock makes replacing an in-flight exclusion with its final
// evidence atomic. Maintenance passes, active grants and I/O remain independent.
type gatewayHistory struct {
	mu       sync.Mutex
	holds    creationHolds
	draining map[*resource]RouterGroup
	writes   mappingWrites
}

// GatewayContinuity compares two settled observations without any gateway I/O.
type GatewayContinuity interface {
	PreservesGateway(index int, router netip.Addr) bool
}

// MappingRoutes checks settled network evidence without gateway I/O.
type MappingRoutes interface {
	PreservesSourceGateways(source netip.Addr) bool
	PreservesMappingRoute(source netip.Addr, index int, router netip.Addr) bool
}

// RetainedMappings records the same decision for the ICE owner and the
// authority. A live grant on a reused port cannot vouch for an older pair.
// The zero value describes an unchanged gateway catalog.
type RetainedMappings struct {
	sources map[netip.Addr]bool
	grants  map[resourceKey]*mappingGrant
}

func (m RetainedMappings) Preserves(binding MappingBinding) bool {
	return m.sources == nil || m.sources[binding.Endpoint.Local.Addr()] ||
		binding.grant != nil && m.grants[resourceKey{binding.Endpoint, binding.Scope}] == binding.grant
}

func (m RetainedMappings) PreservesEndpoint(e Endpoint) bool {
	return m.sources == nil || m.sources[e.Local.Addr()] || m.grants[resourceKey{endpoint: e}] != nil
}

// RetainMappingRoutes runs after destination lookups. A lease may have
// expired or changed owners while the caller was outside its lock.
func (a *Authority) RetainMappingRoutes(change MappingRoutes) RetainedMappings {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.config.Now()
	kept := RetainedMappings{sources: make(map[netip.Addr]bool)}
	a.retainBindingsLocked(func(key resourceKey) bool {
		ip := key.endpoint.Local.Addr()
		stable, checked := kept.sources[ip]
		if !checked {
			stable = change.PreservesSourceGateways(ip)
			kept.sources[ip] = stable
		}
		if stable || kept.grants[key] != nil {
			return true
		}
		r := a.resources[key]
		if !a.currentBinding(key, r) || !r.term.current(now) {
			return false
		}
		grant := r.term.grant
		index, err := strconv.Atoi(key.endpoint.Egress)
		if err != nil || grant == nil || !change.PreservesMappingRoute(ip, index, grant.router) {
			return false
		}
		if kept.grants == nil {
			kept.grants = make(map[resourceKey]*mappingGrant)
		}
		kept.grants[key] = grant
		r.creation.retainRoutes(change, ip, index)
		slog.Debug("gateway_grant_retained", "generation", key.endpoint.Generation,
			"egress", key.endpoint.Egress, "protocol", key.endpoint.Protocol, "fallback_slots", len(r.creation.slots))
		return true
	})
	return kept
}

// The route permitting discovery may differ from the responding server.
func (g *gatewayCandidate) route() netip.Addr {
	if source, ok := g.Gateway.(discoveryGateway); ok {
		return source.DiscoveryRouter()
	}
	return g.router
}

// A later renewal failure must not reopen the removed backup.
func (p *creationPlan) retainRoutes(change MappingRoutes, ip netip.Addr, index int) {
	p.slots = slices.DeleteFunc(p.slots, func(slot creationSlot) bool {
		router := slot.candidate.route()
		return !router.IsValid() || !change.PreservesMappingRoute(ip, index, router)
	})
}

// RetainBindings ends a socket's ownership even during idle grace. A later
// demand can have the exact same tuple and generation after a warm rebind.
// It reports whether a lease needs cleanup if regular maintenance stops.
// Keep the old handle until serialized maintenance can drain its last write.
// The predicate must be pure and must not reenter the authority.
func (a *Authority) RetainBindings(preserves func(Endpoint) bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.retainBindingsLocked(func(key resourceKey) bool { return preserves(key.endpoint) })
}

func (a *Authority) retainBindingsLocked(preserves func(resourceKey) bool) bool {
	cleanup := false
	for id, d := range a.demands {
		if !preserves(resourceKey{d.Endpoint, d.Scope}) {
			delete(a.demands, id)
		}
	}
	for key, r := range a.resources {
		if r.retired || preserves(key) {
			continue
		}
		a.beginDrainLocked(r, r.term)
		cleanup = cleanup || r.term != nil
		if r.cancel != nil {
			r.cancel()
		}
		slog.Debug("gateway_binding_retired", "generation", key.endpoint.Generation,
			"egress", key.endpoint.Egress, "protocol", key.endpoint.Protocol, "in_flight", r.cancel != nil)
		a.signal()
	}
	return cleanup
}

// A new generation can bind the same port before a cleanup worker even starts.
// During discovery the responder may still be unknown. Once a grant arrives
// only its actual router group needs to wait for the delete.
func (a *Authority) beginDrainLocked(r *resource, term *leaseTerm) {
	r.retired = true
	g := r.writeGateway
	if g == nil {
		return
	}
	if term != nil {
		a.draining[r] = term.mapping.routers
	} else if r.cancel != nil {
		a.draining[r] = r.creation.possibleResponders(g)
	}
}

// An interface number and a private gateway address alone cannot prove that a
// new link is still the old one. Forget both pending writes and port conflicts
// on disconnected routes before admitting demand.
func (a *Authority) RetainGateways(change GatewayContinuity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.closed {
		a.retainGatewaysLocked(change)
	}
}

// When there is no continuity evidence, retirement also ends the network.
func (a *Authority) RetireSockets(generation uint64, change GatewayContinuity) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	a.retireLocked(generation)
	a.retainGatewaysLocked(change)
}

func (a *Authority) retainGatewaysLocked(change GatewayContinuity) {
	// Many listeners and server aliases can share the same network lookup.
	checked := make(map[routerKey]bool)
	preserved := func(route routerKey) bool {
		if kept, ok := checked[route]; ok {
			return kept
		}
		kept := route.preservedBy(change)
		checked[route] = kept
		return kept
	}
	// Losing continuity is final for this write, even if the route comes back
	// before the grant or the deletion reply arrives. Include earlier owners
	// that no longer receive network observations.
	checkWrite := func(r *resource) {
		if g := r.writeGateway; g != nil && !preserved(r.key().router(g.route())) {
			r.writeGateway = nil
			delete(a.draining, r)
		}
	}
	for _, r := range a.resources {
		checkWrite(r)
	}
	for r := range a.draining {
		checkWrite(r)
	}
	for router, records := range a.holds {
		before := len(records)
		for target, hold := range records {
			route := router
			if hold.gatewayRoute.IsValid() {
				route = target.router(hold.gatewayRoute)
			}
			if !preserved(route) {
				delete(records, target)
			}
		}
		if len(records) < before {
			slog.Debug("gateway_holds_retired", "egress", router.egress, "gateway", router.addr, "records", before-len(records))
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

// Stop admission before handing off the continuous gateway history. Close
// still drains this owner's leases but cannot erase the successor's evidence.
func (a *Authority) Successor(config Config) *Authority {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stopLocked()
	next := newAuthority(config, a.gatewayHistory)
	next.retiredThrough = a.retiredThrough
	if len(a.draining) != 0 || len(a.holds) != 0 {
		slog.Debug("gateway_history_handoff", "retired_through", a.retiredThrough,
			"pending_writes", len(a.draining), "held_routers", len(a.holds))
	}
	return next
}
