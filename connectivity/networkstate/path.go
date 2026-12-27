package networkstate

import (
	"net/netip"
	"slices"
)

// BoundPath identifies the traffic using a socket. Different receivers can
// share the source IP without sharing a forwarding decision.
type BoundPath struct {
	Source, Destination netip.Addr
}

// OnLink requires a unique attachment and a connected prefix. Neither a
// private address nor an ICE host candidate rules out a routed connection.
func (s State) OnLink(path BoundPath) bool {
	local, ok := s.boundSource(path)
	return ok && local.reachesOnLink(path.Destination)
}

func (s State) boundSource(path BoundPath) (Address, bool) {
	src, dst := path.Source, path.Destination
	if !src.IsGlobalUnicast() || !dst.IsGlobalUnicast() || src.BitLen() != dst.BitLen() || dst.Zone() != "" {
		return Address{}, false
	}
	// Socket admission collapses duplicate IPs. Neither the remote IP nor a
	// matching next hop tells us which adapter owns such a bind.
	var local Address
	for _, addr := range s.Addresses {
		if addr.IP != src {
			continue
		}
		if local.IP.IsValid() {
			return Address{}, false
		}
		local = addr
	}
	return local, local.IP.IsValid() && !s.hasPolicyRoute(local)
}

func (a Address) reachesOnLink(dst netip.Addr) bool {
	// The connected prefix must be more specific than either default half.
	return a.OnLinkPrefix.Bits() > 1 && a.OnLinkPrefix.Contains(a.IP) && a.OnLinkPrefix.Contains(dst)
}

type PathContinuity string

const (
	PathUnconfirmed PathContinuity = "unconfirmed"
	PathChanged     PathContinuity = "changed"
	PathPreserved   PathContinuity = "preserved"
)

// ComparePath narrows a source-wide change to one admitted peer. This proof
// says nothing about another destination or the validity of a router lease.
func (before State) ComparePath(after State, path BoundPath) PathContinuity {
	local, ok := before.boundSource(path)
	if !ok {
		return PathUnconfirmed
	}
	a, b := before.forSource(path.Source), after.forSource(path.Source)
	if !a.sameLinks(b) {
		return PathChanged
	}
	if b.hasPolicyRoute(local) {
		return PathUnconfirmed
	}
	if local.reachesOnLink(path.Destination) {
		return PathPreserved
	}
	old, ok := a.boundHop(path)
	next, known := b.boundHop(path)
	if !ok || !known {
		return PathUnconfirmed
	}
	if old != next {
		return PathChanged
	}
	return PathPreserved
}

func (s State) hasPolicyRoute(local Address) bool {
	return slices.ContainsFunc(s.Routes, func(r Route) bool {
		return r.Origin != RouteMain && r.AppliesTo(local.InterfaceIndex, local.IP)
	})
}

// A mapped pair identifies the local endpoint but may not identify its
// router. Adding another eligible router cannot invalidate the old grant.
func (before State) RetainsSourceGateways(after State, source netip.Addr) bool {
	a, b := before.forSource(source), after.forSource(source)
	if !a.sameLinks(b) {
		return false
	}
	old, next := a.bindings(), b.bindings()
	for grant := range old {
		if _, retained := next[grant]; !retained {
			return false
		}
	}
	return len(old) != 0
}

func (s State) boundHop(path BoundPath) (routeHop, bool) {
	half := destinationHalf(path.Destination)
	var hop routeHop
	for _, exit := range s.forwarding() {
		if exit.source.ip != path.Source || exit.half != half {
			continue
		}
		// Equal-cost paths can hash the flow differently. Require a single
		// observed next hop rather than guessing which one carried the pair.
		if hop.index != 0 {
			return routeHop{}, false
		}
		hop = exit.hop
	}
	return hop, hop.index != 0
}
