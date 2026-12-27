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

type PathContinuity string

const (
	PathUnconfirmed PathContinuity = "unconfirmed"
	PathChanged     PathContinuity = "changed"
	PathPreserved   PathContinuity = "preserved"
)

// ComparePath narrows a source-wide change to one admitted peer. This proof
// says nothing about another destination or the validity of a router lease.
func (before State) ComparePath(after State, path BoundPath) PathContinuity {
	src, dst := path.Source, path.Destination
	if !src.IsGlobalUnicast() || !dst.IsGlobalUnicast() || src.BitLen() != dst.BitLen() || dst.Zone() != "" {
		return PathUnconfirmed
	}
	a, b := before.forSource(src), after.forSource(src)
	if !a.sameLinks(b) {
		return PathChanged
	}
	// Socket admission collapses duplicate IPs. Neither the remote IP nor a
	// matching next hop tells us which adapter owns such a bind.
	if len(a.Addresses) == 0 || slices.ContainsFunc(a.Addresses[1:], func(addr Address) bool { return addr.IP == src }) {
		return PathUnconfirmed
	}
	local := a.Addresses[0]
	if a.hasPolicyRoute(local) || b.hasPolicyRoute(local) {
		return PathUnconfirmed
	}
	// A connected prefix is more specific than either default half. Never
	// infer LAN adjacency from private address space or ICE candidate type.
	if local.OnLinkPrefix.Bits() > 1 && local.OnLinkPrefix.Contains(src) && local.OnLinkPrefix.Contains(dst) {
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
