package reachability

import (
	"net/netip"
	"slices"
)

// A gateway catalog is shared across local addresses, ports and protocols
// within an egress and address family. A delayed change from an earlier
// network generation must never reset attempts on the current connection.
type GatewayNetwork struct {
	generation uint64
	egress     string
	ipv4       bool
}

func NewGatewayNetwork(generation uint64, egress string, address netip.Addr) GatewayNetwork {
	return GatewayNetwork{generation: generation, egress: egress, ipv4: address.Is4()}
}

func (e Endpoint) GatewayNetwork() GatewayNetwork {
	return NewGatewayNetwork(e.Generation, e.Egress, e.Local.Addr())
}

// CreationGroups on a discovery gateway must return a cache snapshot without
// waiting for I/O. The authority admits those exact groups under its lock.
type discoveryGateway interface {
	multiRouterGateway
	DiscoveryRouter() netip.Addr
}

func (p *creationPlan) hasDiscovery() bool {
	for i := range p.slots {
		if _, ok := p.slots[i].candidate.Gateway.(discoveryGateway); ok {
			return true
		}
	}
	return false
}

func (p *creationPlan) refresh(gateways []gatewayCandidate, req Request) {
	p.refreshPending = false
	if !p.hasDiscovery() {
		p.reset()
		return
	}
	for i := range p.slots {
		slot := &p.slots[i]
		if source, ok := slot.candidate.Gateway.(discoveryGateway); ok {
			slot.refresh(gateways, req, source.DiscoveryRouter())
		}
	}
}

func (slot *creationSlot) refresh(gateways []gatewayCandidate, req Request, router netip.Addr) {
	// A stale or inapplicable source cannot authorize a new write, even
	// when a previously deferred group's hold expires during rediscovery.
	slot.pending.gateway = nil
	for i := range gateways {
		candidate := &gateways[i]
		source, ok := candidate.Gateway.(discoveryGateway)
		if !ok || source.DiscoveryRouter() != router || !candidate.applicable(req) {
			continue
		}
		groups, err := source.CreationGroups(req)
		if err == nil && len(groups) != 0 {
			slot.candidate = candidate
			slot.admitGroups(router, groups)
		}
		return
	}
}

func (slot *creationSlot) admitGroups(router netip.Addr, groups []RouterGroup) {
	if slices.EqualFunc(slot.offered, groups, slices.Equal[RouterGroup]) {
		if len(slot.pending.groups) != 0 {
			slot.pending.gateway = slot.candidate
		}
		return
	}
	// A cold cache temporarily advertises the default router. Keep the
	// previous result for comparison when discovery completes.
	if len(slot.offered) != 0 && len(groups) == 1 && slices.Equal(groups[0], RouterGroup{router}) {
		return
	}
	remaining := groups
	if len(slot.offered) != 0 {
		// A new independent server does not buy a second attempt on a
		// consumed group. Preserve aliases together for write exclusions.
		remaining = slices.DeleteFunc(slices.Clone(groups), func(group RouterGroup) bool {
			same := func(other RouterGroup) bool { return slices.Equal(group, other) }
			return slices.ContainsFunc(slot.offered, same) && !slices.ContainsFunc(slot.pending.groups, same)
		})
	}
	slot.offered = groups
	slot.pending = creationTarget{}
	if len(remaining) != 0 {
		slot.pending = creationTarget{gateway: slot.candidate, groups: remaining}
	}
}

// RefreshUnavailable consumes a discovery-catalog change, not a retry timer.
// Only resources with live content demand and no successful lease are eligible;
// the next background maintenance pass remains bounded by normal gateway limits.
func (a *Authority) RefreshUnavailable(changed []GatewayNetwork) {
	var refreshed []resourceKey
	a.mu.Lock()
	now := a.config.Now()
	for key, resource := range a.resources {
		// A resource with no applicable gateways has nothing to rewind or retry.
		if len(resource.creation.slots) == 0 {
			continue
		}
		network := key.endpoint.GatewayNetwork()
		// A forwarding-only change can replace a socket without replacing
		// the discovery catalog shared with unaffected receivers.
		if a.catalogGeneration != 0 {
			network.generation = a.catalogGeneration
		}
		if !slices.Contains(changed, network) {
			continue
		}
		if resource.term != nil && resource.term.canRenew(now) {
			continue
		}
		if !a.needed(key, now, false) {
			continue
		}
		refreshed = append(refreshed, key)
		// Wake retirement at expiry. It always reopens the plan under
		// the last write's hold, regardless of the discovery event.
		if resource.term != nil {
			continue
		}
		resource.creation.refreshPending = true
	}
	a.mu.Unlock()
	if len(refreshed) == 0 {
		return
	}
	a.signal()
	for _, key := range refreshed {
		a.emit(Event{Kind: "gateway-catalog-changed", Endpoint: key.endpoint, Scope: key.scope})
	}
}
