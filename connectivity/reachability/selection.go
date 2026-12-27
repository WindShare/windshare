package reachability

import "net/netip"

// MappingProtocols describes the traffic through the mapping. The gateway
// control protocol itself can use UDP for both kinds of mappings.
type MappingProtocols uint8

const (
	MapUDP MappingProtocols = 1 << iota
	MapTCP
)

// Nil means an interface-wide default. Scoped routers share one client
// across all allowed sources, with independent grants for each transport.
type GatewaySources map[netip.Addr]MappingProtocols

func (s GatewaySources) Allows(ip netip.Addr) bool {
	return s == nil || s[ip] != 0
}

func (s GatewaySources) AllowsEndpoint(endpoint Endpoint) bool {
	if s == nil {
		return true
	}
	allowed := s[endpoint.Local.Addr()]
	return (endpoint.Protocol == UDP && allowed&MapUDP != 0) ||
		(endpoint.Protocol == TCP && allowed&MapTCP != 0)
}

// Selector is optionally implemented by a Gateway to scope itself to matching
// endpoints. Gateways that do not implement Selector are treated as applicable
// to every endpoint.
//
// Applicable must be pure and non-blocking because Authority builds each
// resource's gateway plan while holding its state lock.
type Selector interface {
	Applicable(Request) bool
}

func (g *gatewayCandidate) applicable(req Request) bool {
	selector, scoped := g.Gateway.(Selector)
	return !scoped || selector.Applicable(req)
}

// HasApplicableGateway uses the same immutable selectors as a wildcard mapping demand.
// It checks eligibility only, without probing a router or reserving a lease.
func (a *Authority) HasApplicableGateway(endpoint Endpoint) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	req := Request{Endpoint: endpoint, Lifetime: a.config.LeaseTTL}
	for i := range a.gateways {
		if a.gateways[i].applicable(req) {
			return true
		}
	}
	return false
}

// Keep candidate identities stable across resources. A vacancy check can
// reopen the same gateway for multiple listeners on the route.
func planGateways(gateways []gatewayCandidate, req Request) []creationSlot {
	var order []creationSlot
	for i := range gateways {
		candidate := &gateways[i]
		if !candidate.applicable(req) {
			continue
		}
		order = append(order, creationSlot{candidate: candidate})
	}
	return order
}
