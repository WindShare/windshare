package reachability

import "net/netip"

// GatewaySources is frozen before publication. Nil means an interface-wide
// default. Scoped routers share one client across all matching endpoints.
type GatewaySources map[netip.Addr]struct{}

func (s GatewaySources) Allows(ip netip.Addr) bool {
	_, ok := s[ip]
	return s == nil || ok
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

// Keep candidate identities stable across resources. A vacancy check can
// reopen the same gateway for multiple listeners on the route.
func planGateways(gateways []gatewayCandidate, req Request) []*gatewayCandidate {
	var order []*gatewayCandidate
	for i := range gateways {
		candidate := &gateways[i]
		if s, ok := candidate.Gateway.(Selector); ok && !s.Applicable(req) {
			continue
		}
		order = append(order, candidate)
	}
	return order
}
