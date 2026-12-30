// Package networkstate freezes address and egress facts for a connectivity generation.
package networkstate

import (
	"cmp"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"time"
)

const (
	ClassEthernet = "ethernet"
	ClassWiFi     = "wifi"
	ClassVPN      = "vpn"
	ClassVirtual  = "virtual"
	ClassUnknown  = "unknown"
)

type Address struct {
	IP             netip.Addr
	OnLinkPrefix   netip.Prefix
	InterfaceIndex int
	InterfaceName  string
	AdapterID      string
	Class          string
	Tentative      bool
	Deprecated     bool
	PreferredUntil time.Time
	ValidUntil     time.Time
}

type State struct {
	Addresses      []Address
	Routes         []Route
	ResumeSequence uint64
	// Ordinary defaults are self-contained. For more complex observations
	// normalization replaces the raw table with immutable forwarding evidence.
	table *mainTable
	paths *forwardingPaths
	// Complete link coverage can justify public ICE without a single
	// next hop that covers the whole destination space.
	uplinks []Route
}

type Snapshot struct {
	generation       uint64
	egressGeneration uint64
	state            State
}

// GenerationID identifies the full settled host observation, including on-link candidates.
func (s Snapshot) GenerationID() uint64 { return s.generation }

// EgressGenerationID is the observation that last changed outbound network facts.
// It travels with the snapshot so pull callers and subscribers agree even if
// several observations coalesce before a subscriber runs.
func (s Snapshot) EgressGenerationID() uint64 { return s.egressGeneration }

func (s Snapshot) Addresses() []Address { return slices.Clone(s.state.Addresses) }
func (s Snapshot) Routes() []Route      { return slices.Clone(s.state.Routes) }

// CandidateRoutes includes ranking evidence with no mapping grant. Gateway
// discovery must use Routes, which requires a concrete route per next hop.
func (s State) CandidateRoutes() []Route {
	if len(s.uplinks) == 0 {
		return s.Routes
	}
	return slices.Concat(s.Routes, s.uplinks)
}

// State gives consumers an independent copy for deriving narrower views of
// a settled observation without changing what other subscribers see.
func (s Snapshot) State() State {
	state := s.state
	state.Addresses, state.Routes = s.Addresses(), s.Routes()
	return state
}

func (s Snapshot) LocalAddresses() []netip.Addr {
	out := make([]netip.Addr, 0, len(s.state.Addresses))
	for _, a := range s.state.Addresses {
		out = append(out, a.IP)
	}
	return out
}

var (
	benchmarkIPv4 = netip.MustParsePrefix("198.18.0.0/15")
	benchmarkIPv6 = netip.MustParsePrefix("2001:2::/48")
)

// BenchmarkAddress covers the non-global RFC 2544 and RFC 5180 ranges.
// Private, shared and ULA space cannot distinguish a proxy from a LAN.
func BenchmarkAddress(ip netip.Addr) bool {
	return ip.Zone() == "" && (benchmarkIPv4.Contains(ip.Unmap()) || benchmarkIPv6.Contains(ip))
}

// BenchmarkTunnel is a local routing hint, never evidence of a public peer.
// Physical lab networks can use these ranges without a proxy.
func (a Address) BenchmarkTunnel() bool {
	return a.Class == ClassVPN && BenchmarkAddress(a.IP)
}

// SyntheticDNSAddress reports whether ip is a DNS-returned RFC 2544 or RFC 5180
// benchmark address that can represent a local TUN or upstream router/gateway
// Fake-IP mapping rather than a host interface or a non-VPN lab network.
func (s Snapshot) SyntheticDNSAddress(ip netip.Addr) bool {
	if !BenchmarkAddress(ip) || len(s.state.Addresses) == 0 {
		return false
	}
	ip = ip.Unmap()
	for _, a := range s.state.Addresses {
		if a.IP == ip {
			return false
		}
		if !a.BenchmarkTunnel() && (a.OnLinkPrefix.Contains(ip) || (a.IP.Is4() == ip.Is4() && BenchmarkAddress(a.IP))) {
			// A non-VPN interface on the same benchmark family identifies a lab network.
			return false
		}
	}
	return true
}

// IsGlobalIPv6 excludes unique-local addresses, which can serve private
// networks without any default route.
func IsGlobalIPv6(ip netip.Addr) bool {
	return ip.Is6() && ip.IsGlobalUnicast() && !ip.IsPrivate()
}

// A global IPv6 source without an applicable default can still reach an
// on-link peer. Keep it in the host snapshot, but exclude it from egress
// comparisons regardless of which sockets a direct connection selected.
func (s State) egressView() State {
	routes := s.CandidateRoutes()
	s.Addresses = slices.DeleteFunc(slices.Clone(s.Addresses), func(a Address) bool {
		return IsGlobalIPv6(a.IP) && !slices.ContainsFunc(routes, func(r Route) bool {
			return r.AppliesTo(a.InterfaceIndex, a.IP)
		})
	})
	return s
}

func normalize(state State, now time.Time) State {
	result := State{
		ResumeSequence: state.ResumeSequence,
	}
	for _, a := range state.Addresses {
		a.IP = a.IP.Unmap()
		if a.InterfaceIndex <= 0 || !a.IP.IsValid() || a.IP.IsUnspecified() || a.IP.IsLoopback() || a.IP.IsMulticast() || a.Tentative || a.Deprecated || (!a.ValidUntil.IsZero() && !now.Before(a.ValidUntil)) || (!a.PreferredUntil.IsZero() && !now.Before(a.PreferredUntil)) {
			continue
		}
		result.Addresses = append(result.Addresses, a)
	}
	slices.SortFunc(result.Addresses, func(a, b Address) int {
		if n := cmp.Compare(a.InterfaceIndex, b.InterfaceIndex); n != 0 {
			return n
		}
		return a.IP.Compare(b.IP)
	})
	result.Addresses = slices.Compact(result.Addresses)
	var cover splitCoverage
	result.paths = state.paths
	if state.table != nil {
		result.paths, cover = state.table.resolvePaths(result.Addresses)
	}
	result.Routes = normalizeRoutes(state.Routes, result.Addresses, cover)
	result.uplinks = state.uplinks
	if state.table != nil {
		result.uplinks = state.table.additionalUplinks(result.Addresses)
	}
	return result
}

// Equivalent compares normalized states. Lifetime countdowns are irrelevant
// until an address loses suitability and disappears during normalization.
func (a State) Equivalent(b State) bool {
	return a.sameAddresses(b) && a.sameRouteObservation(b)
}

func (a State) sameRouteObservation(b State) bool {
	if !slices.Equal(a.Routes, b.Routes) || !slices.Equal(a.uplinks, b.uplinks) {
		return false
	}
	// Settled observations usually have the same representation. Compare
	// them directly before filtering exits for narrower consumer views.
	if a.table == nil && b.table == nil && a.paths.equal(b.paths) {
		return true
	}
	return a.sameForwardingPaths(b)
}

func (a State) sameAddresses(b State) bool {
	return a.ResumeSequence == b.ResumeSequence &&
		slices.EqualFunc(a.Addresses, b.Addresses, Address.Equivalent)
}

func (a State) sameAttachments(b State) bool {
	return a.ResumeSequence == b.ResumeSequence &&
		slices.EqualFunc(a.Addresses, b.Addresses, Address.SameAttachment)
}

// SameNetwork compares outbound forwarding, including the scope of a
// default even when its position in the ordered list hasn't changed.
func (a State) SameNetwork(b State) bool {
	return a.sameAddresses(b) && a.sameGatewayGrants(b) && a.sameForwardingPaths(b) &&
		slices.Equal(a.scopedDefaults(), b.scopedDefaults()) && slices.Equal(a.additionalCoverage(), b.additionalCoverage())
}

// Where a main-table default already covers the source, a cheaper combination
// of halves changes only ICE rank. Elsewhere the uplink itself proves coverage.
func (s State) additionalCoverage() []Route {
	var coverage []Route
	for _, u := range s.uplinks {
		if u.Source.IsSingleIP() && slices.ContainsFunc(s.Routes, func(r Route) bool {
			return r.Origin == RouteMain && r.AppliesTo(u.InterfaceIndex, u.Source.Addr())
		}) {
			continue
		}
		u.Metric = 0
		coverage = append(coverage, u)
	}
	return coverage
}

// SameBindings compares all sources in the two views, independent of ICE rank.
func (a State) SameBindings(b State) bool {
	return a.SameGatewayInputs(b) && a.SameForwarding(b)
}

// A connected route can gain or lose peers without changing either
// default half. Only the selected destination can narrow that change.
func (a State) SameForwarding(b State) bool {
	return slices.Equal(a.connectedRoutes(), b.connectedRoutes()) && slices.Equal(a.forwarding(), b.forwarding())
}

// Discovery binds local addresses and consumes the OS's gateway grants.
// A connected prefix describes peer reachability, not a new mapping grant.
func (a State) SameGatewayInputs(b State) bool {
	return a.sameAttachments(b) && a.sameGatewayGrants(b)
}

func (a State) sameGatewayGrants(b State) bool {
	return slices.Equal(a.Routes, b.Routes) || maps.Equal(a.bindings(), b.bindings())
}

// A tunnel on a different interface can still win either destination half.
// Keep all competing routes when narrowing the source set.
func (s State) forSource(ip netip.Addr) State {
	view := s
	view.Addresses = nil
	for _, a := range s.Addresses {
		if a.IP == ip {
			view.Addresses = append(view.Addresses, a)
		}
	}
	return view
}

// A host-only binding can be reused for arbitrary peers only while its
// connected prefix survives. It never needs a router discovery address.
func (a State) SameHostBinding(b State, ip netip.Addr) bool {
	before := a.forSource(ip)
	return len(before.Addresses) != 0 && before.sameAddresses(b.forSource(ip))
}

func (s State) forSourceWithDiscovery(ip netip.Addr) State {
	view := s.forSource(ip)
	// IPv6 SSDP needs a link-local address even when the selected ICE
	// socket uses a global address on the same adapter.
	if ip.Is6() {
		sources := view.Addresses
		for _, a := range s.Addresses {
			if a.IP.Is6() && a.IP.IsLinkLocalUnicast() && slices.ContainsFunc(sources, func(source Address) bool {
				return a.InterfaceIndex == source.InterfaceIndex
			}) {
				view.Addresses = append(view.Addresses, a)
			}
		}
	}
	return view
}

func (a State) SameSourceBindings(b State, ip netip.Addr) bool {
	return a.forSourceWithDiscovery(ip).SameBindings(b.forSourceWithDiscovery(ip))
}

// SameAttachment compares the identity of a usable address after normalization.
// A prefix change can affect routing without replacing the socket's adapter.
func (a Address) SameAttachment(b Address) bool {
	return a.IP == b.IP && a.InterfaceIndex == b.InterfaceIndex && a.AdapterID == b.AdapterID &&
		a.InterfaceName == b.InterfaceName && a.Class == b.Class
}

func (a Address) Equivalent(b Address) bool {
	a.PreferredUntil, a.ValidUntil = time.Time{}, time.Time{}
	b.PreferredUntil, b.ValidUntil = time.Time{}, time.Time{}
	return a == b
}

type Observer struct {
	Debounce     time.Duration
	current      Snapshot
	pending      State
	pendingSince time.Time
	pendingSet   bool
}

func (o *Observer) continuesPendingChange(state State) bool {
	if o.pending.Equivalent(state) {
		return true
	}
	// A new network can settle while its backup routes trade places.
	// On the current network the ranking itself must settle before publication.
	if !o.pending.SameNetwork(state) || o.current.state.SameNetwork(state) {
		return false
	}
	slog.Debug("network_debounce_retained", "observation", o.current.generation,
		"pending_since", o.pendingSince, "reason", "stable_network_target")
	return true
}

func (o *Observer) Observe(state State, now time.Time) (Snapshot, bool) {
	state = normalize(state, now)
	if o.current.generation == 0 {
		o.current = Snapshot{generation: 1, egressGeneration: 1, state: state}
		return o.current, true
	}
	if o.current.state.Equivalent(state) {
		o.pendingSet = false
		return o.current, false
	}
	if !o.pendingSet || !o.continuesPendingChange(state) {
		o.pending = state
		o.pendingSince = now
		o.pendingSet = true
	}
	if now.Sub(o.pendingSince) < o.Debounce {
		return o.current, false
	}
	generation := o.current.generation + 1
	egress := generation
	if o.current.state.egressView().SameNetwork(state.egressView()) {
		egress = o.current.egressGeneration
		slog.Debug("network_egress_retained", "observation", generation, "egress_generation", egress)
	} else if !o.current.state.sameRouteObservation(state) {
		// Route preference can change without adding an address or a gateway.
		// Log only settled transitions, without exposing local IPs.
		slog.Debug("network_routes_changed", "observation", generation, "previous_egress_generation", o.current.egressGeneration,
			"previous_routes", len(o.current.state.Routes), "routes", len(state.Routes),
			"forwarding_changed", !o.current.state.SameForwarding(state),
			"unbound_forwarding_changed", !slices.Equal(o.current.state.unboundForwarding(), state.unboundForwarding()))
	}
	o.current = Snapshot{generation: generation, egressGeneration: egress, state: state}
	o.pendingSet = false
	return o.current, true
}
