package networkstate

import (
	"log/slog"
	"net/netip"
	"slices"
)

// BoundPath identifies the traffic using a socket. Different receivers can
// share the source IP without sharing a forwarding decision.
type BoundPath struct {
	Source, Destination netip.Addr
}

// PathLookup samples the system's forwarding decision for a source-bound
// socket. An invalid gateway denotes a directly attached destination.
type PathLookup func(BoundPath) (interfaceIndex int, gateway netip.Addr, err error)

// DestinationChanges identifies families where a fresh system lookup can
// reveal a more specific route hidden from the default-route snapshot.
type DestinationChanges struct {
	ipv4, ipv6 destinationChange
}

type destinationChange uint8

const (
	noDestinationChange destinationChange = iota
	isolatedVirtualLink
	possibleRedirect
)

func (c DestinationChanges) forSource(source netip.Addr) destinationChange {
	if source.Is4() {
		return c.ipv4
	}
	if source.Is6() {
		return c.ipv6
	}
	return noDestinationChange
}

// Affects includes isolated links because a system lookup can reveal a
// specific route that the default-route snapshot does not cover.
func (c DestinationChanges) Affects(source netip.Addr) bool {
	return c.forSource(source) != noDestinationChange
}

// RequiresProof excludes mere changes in the inventory of isolated LANs.
// A live binding can survive those even without a prior destination lookup.
func (c DestinationChanges) RequiresProof(source netip.Addr) bool {
	return c.forSource(source) == possibleRedirect
}

func (before State) DestinationChanges(after State) DestinationChanges {
	changed := func(ipv4 bool) destinationChange {
		a, b := before.pathFamily(ipv4), after.pathFamily(ipv4)
		if a.sameAddresses(b) && slices.Equal(a.unboundForwarding(), b.unboundForwarding()) {
			return noDestinationChange
		}
		if a.addsIsolatedLinksTo(b) || b.addsIsolatedLinksTo(a) {
			return isolatedVirtualLink
		}
		return possibleRedirect
	}
	return DestinationChanges{ipv4: changed(true), ipv6: changed(false)}
}

// A VPN can redirect a single peer even without a default. Limit the
// exception to new virtual LANs disjoint from every existing attachment,
// with no uplink of their own and unchanged forwarding for old sources.
func (s State) addsIsolatedLinksTo(old State) bool {
	if len(s.Addresses) <= len(old.Addresses) || s.ResumeSequence != old.ResumeSequence {
		return false
	}
	remaining := old.Addresses
	routes := s.CandidateRoutes()
	for _, a := range s.Addresses {
		if len(remaining) > 0 && a.Equivalent(remaining[0]) {
			remaining = remaining[1:]
			continue
		}
		if a.Class != ClassVirtual || slices.ContainsFunc(routes, func(r Route) bool {
			return r.AppliesTo(a.InterfaceIndex, a.IP)
		}) {
			return false
		}
		for _, b := range old.Addresses {
			if a.InterfaceIndex == b.InterfaceIndex || a.IP == b.IP || a.OnLinkPrefix.Overlaps(b.OnLinkPrefix) ||
				a.OnLinkPrefix.Contains(b.IP) || b.OnLinkPrefix.Contains(a.IP) {
				return false
			}
		}
	}
	s.Addresses = old.Addresses
	return len(remaining) == 0 && slices.Equal(s.unboundForwarding(), old.unboundForwarding())
}

func (s State) pathFamily(ipv4 bool) State {
	view := s
	view.Addresses = nil
	for _, a := range s.Addresses {
		if a.IP.Is4() == ipv4 && a.IP.IsGlobalUnicast() {
			view.Addresses = append(view.Addresses, a)
		}
	}
	return view
}

// A route sampled at ICE selection cannot be reconstructed by looking up
// the old peer after the network has already changed.
type PathObservation struct {
	path   BoundPath
	hop    routeHop
	onLink bool
}

func (o PathObservation) OnLink() bool { return o.onLink }
func (o PathObservation) Known() bool  { return o.hop.index != 0 }

func (s State) ObservePath(path BoundPath, lookup PathLookup) PathObservation {
	o := PathObservation{path: path}
	local, ok := s.boundSource(path)
	if !ok {
		return o
	}
	inside := local.sharesPrefix(path.Destination)
	switch {
	case lookup != nil:
		index, gateway, err := lookup(path)
		if err != nil || index <= 0 {
			slog.Debug("direct_route_unconfirmed", "interface_index", local.InterfaceIndex, "ipv6", path.Source.Is6(), "error", err)
			return o
		}
		o.hop = routeHop{index, gateway}
	case inside:
		// Sources without destination lookups supply only connected prefixes
		// and default routes. Never fall back to a prefix after a failed lookup.
		o.hop = routeHop{index: local.InterfaceIndex}
	default:
		o.hop = s.forSource(path.Source).boundHop(path)
	}
	o.onLink = inside && o.hop.index == local.InterfaceIndex && !o.hop.gateway.IsValid()
	return o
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

func (a Address) sharesPrefix(dst netip.Addr) bool {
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
func (before State) ComparePath(after State, old, next PathObservation) PathContinuity {
	if !old.Known() || old.path != next.path {
		return PathUnconfirmed
	}
	a, b := before.forSource(old.path.Source), after.forSource(old.path.Source)
	if !a.sameAttachments(b) {
		return PathChanged
	}
	if !next.Known() {
		return PathUnconfirmed
	}
	// A gatewayless default can have the same hop as a connected route.
	// Losing the latter also loses evidence that the pair bypasses a lease.
	if old.hop != next.hop || old.onLink != next.onLink {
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
	a, b := before.forSourceWithDiscovery(source), after.forSourceWithDiscovery(source)
	if !a.sameAttachments(b) {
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

// A grant tied to one default router can survive loss of a sibling default.
// Policy routing can take permission away from a single transport even when
// the main route is still listed. Leave those cases to the full comparison.
func (before State) RetainsMappingRoute(after State, source netip.Addr, index int, router netip.Addr) bool {
	a, b := before.forSourceWithDiscovery(source), after.forSourceWithDiscovery(source)
	if !a.sameAttachments(b) || !router.IsValid() || router.Is4() != source.Is4() {
		return false
	}
	attached := func(addr Address) bool { return addr.InterfaceIndex == index && addr.IP == source }
	if !slices.ContainsFunc(a.Addresses, attached) {
		return false
	}
	onRoute := func(s State) bool {
		found := false
		for _, route := range s.Routes {
			if !route.AppliesTo(index, source) {
				continue
			}
			if route.Origin != RouteMain {
				return false
			}
			found = found || route.Gateway == router
		}
		return found
	}
	return onRoute(a) && onRoute(b)
}

func (s State) boundHop(path BoundPath) routeHop {
	half := destinationHalf(path.Destination)
	var hop routeHop
	for _, exit := range s.forwarding() {
		if exit.source.ip != path.Source || exit.half != half {
			continue
		}
		// Equal-cost paths can hash the flow differently. Require a single
		// observed next hop rather than guessing which one carried the pair.
		if hop.index != 0 {
			return routeHop{}
		}
		hop = exit.hop
	}
	return hop
}
