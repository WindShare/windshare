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

// RouterSource distinguishes a speculative default from a server explicitly
// provisioned for this network, even when both have the same address.
type RouterSource uint8

const (
	DefaultRouterFallback RouterSource = iota
	ProvisionedRouters
)

type RouterOffer struct {
	Source RouterSource
	Groups []RouterGroup
}

// DiscoverRouters returns an immutable snapshot without waiting for I/O.
// If the requested source is unavailable, subscribe to its completion.
type discoveryGateway interface {
	multiRouterGateway
	DiscoveryRouter() netip.Addr
	DiscoverRouters(required RouterSource) RouterOffer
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
		// Fresh requests may probe immediately. A retained request needs
		// explicit evidence before replacing a provisioned server set.
		offer := source.DiscoverRouters(slot.discovery.current.Source)
		if len(offer.Groups) != 0 {
			slot.candidate = candidate
			slot.admitGroups(offer)
		}
		return
	}
}

// A plan reset starts a fresh creation cycle. Catalog replacement alone
// must not give a returning server another window in the current cycle.
type discoveryProgress struct {
	current RouterOffer
	spent   []RouterGroup
}

func (group RouterGroup) covers(other RouterGroup) bool {
	for _, addr := range other {
		if !slices.Contains(group, addr) {
			return false
		}
	}
	return true
}

func containsGroup(groups []RouterGroup, group RouterGroup) bool {
	// Preference order can change without creating an independent server.
	return slices.ContainsFunc(groups, func(other RouterGroup) bool {
		return group.covers(other) && other.covers(group)
	})
}

func (slot *creationSlot) admitGroups(offer RouterOffer) {
	progress := &slot.discovery
	if slices.EqualFunc(progress.current.Groups, offer.Groups, slices.Equal[RouterGroup]) {
		progress.current = offer
		if len(slot.pending.groups) != 0 {
			slot.pending.gateway = slot.candidate
		}
		return
	}
	remaining := progress.replace(offer, slot.pending.groups)
	slot.pending = creationTarget{}
	if len(remaining) != 0 {
		slot.pending = creationTarget{gateway: slot.candidate, groups: remaining}
	}
}

func (p *discoveryProgress) replace(offer RouterOffer, deferred []RouterGroup) []RouterGroup {
	// Only groups that left the pending set consumed their probe window.
	// A hold can defer an entire server, including all of its aliases.
	for _, group := range p.current.Groups {
		if !containsGroup(deferred, group) && !containsGroup(p.spent, group) {
			p.spent = append(p.spent, group)
		}
	}
	p.current = offer
	remaining := offer.Groups
	if len(p.spent) != 0 {
		remaining = slices.DeleteFunc(slices.Clone(remaining), func(group RouterGroup) bool {
			return containsGroup(p.spent, group)
		})
	}
	// A retained socket can see arbitrarily many catalogs. Bound its history
	// like other gateway records without evicting spent probes to make room.
	if room := DefaultCapacity - len(p.spent); len(remaining) > room {
		remaining = remaining[:room]
		p.current.Groups = remaining
	}
	return remaining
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
