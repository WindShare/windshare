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

// RefreshUnavailable consumes a discovery-catalog change, not a retry timer.
// Only resources with live content demand and no successful lease are eligible;
// the next background maintenance pass remains bounded by normal gateway limits.
func (a *Authority) RefreshUnavailable(changed []GatewayNetwork) {
	var refreshed []resourceKey
	a.mu.Lock()
	now := a.config.Now()
	for key, resource := range a.resources {
		// A resource with no applicable gateways has nothing to rewind or retry.
		if len(resource.creation.catalog) == 0 {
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
		if resource.cancel != nil {
			resource.refreshPending = true
		} else {
			resource.creation.reset()
		}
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
