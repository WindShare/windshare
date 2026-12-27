// Package networkstate freezes address and egress facts for a connectivity generation.
package networkstate

import (
	"cmp"
	"log/slog"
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
	exits          mainExits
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

// State gives consumers an independent copy for deriving narrower views of
// a settled observation without changing what other subscribers see.
func (s Snapshot) State() State {
	return State{Addresses: s.Addresses(), Routes: s.Routes(), ResumeSequence: s.state.ResumeSequence,
		exits: mainExits{v4: slices.Clone(s.state.exits.v4), v6: slices.Clone(s.state.exits.v6)}}
}

func (s Snapshot) LocalAddresses() []netip.Addr {
	out := make([]netip.Addr, 0, len(s.state.Addresses))
	for _, a := range s.state.Addresses {
		out = append(out, a.IP)
	}
	return out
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
	s.Addresses = slices.DeleteFunc(slices.Clone(s.Addresses), func(a Address) bool {
		return IsGlobalIPv6(a.IP) && !slices.ContainsFunc(s.Routes, func(r Route) bool {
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
	result.Routes = normalizeRoutes(state.Routes, result.Addresses)
	result.exits.v4 = normalizeExits(state.exits.v4, result.Addresses)
	result.exits.v6 = normalizeExits(state.exits.v6, result.Addresses)
	return result
}

// Equivalent compares normalized states. Lifetime countdowns are irrelevant
// until an address loses suitability and disappears during normalization.
func (a State) Equivalent(b State) bool {
	return a.sameLinks(b) && slices.Equal(a.Routes, b.Routes)
}

func (a State) sameLinks(b State) bool {
	return a.ResumeSequence == b.ResumeSequence && a.sameExits(b) &&
		slices.EqualFunc(a.Addresses, b.Addresses, Address.Equivalent)
}

// SameNetwork compares outbound forwarding, including the scope of a
// default even when its position in the ordered list hasn't changed.
func (a State) SameNetwork(b State) bool {
	return outboundRoutes.equal(a, b)
}

// SameBindings compares the link, source and gateway evidence that an
// existing allocation depends on. New allocations see the full snapshot.
func (a State) SameBindings(b State) bool {
	return boundRoutes.equal(a, b)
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
	if !o.pendingSet || !o.pending.Equivalent(state) {
		o.pending = state
		o.pendingSince = now
		o.pendingSet = true
	}
	if now.Sub(o.pendingSince) < o.Debounce {
		return o.current, false
	}
	generation := o.current.generation + 1
	egress := generation
	exitsChanged := !o.current.state.sameExits(state)
	if o.current.state.egressView().SameNetwork(state.egressView()) {
		egress = o.current.egressGeneration
		slog.Debug("network_egress_retained", "observation", generation, "egress_generation", egress)
	} else if !slices.Equal(o.current.state.Routes, state.Routes) || exitsChanged {
		// Route preference can change without adding an address or a gateway.
		// Log only settled transitions, without exposing local IPs.
		slog.Debug("network_routes_changed", "observation", generation, "previous_egress_generation", o.current.egressGeneration,
			"previous_routes", len(o.current.state.Routes), "routes", len(state.Routes),
			"explicit_exits_changed", exitsChanged)
	}
	o.current = Snapshot{generation: generation, egressGeneration: egress, state: state}
	o.pendingSet = false
	return o.current, true
}
