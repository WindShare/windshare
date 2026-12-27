package socketauthority

import (
	"log/slog"
	"net/netip"
	"slices"

	"github.com/pion/ice/v4"
)

// Keep request identity even when a listener reports a different IPv6 zone.
// A missing socket without an error was skipped, not refused by the OS.
type addressBinding struct {
	source   netip.Addr
	hostOnly bool
	udp      udpEndpoint
	udpErr   error
	tcp      tcpEndpoint
	tcpErr   error
}

// BindingValidator must be pure. The authority owns bind results, including
// those of superseded allocations still held by a running ICE provider.
type BindingValidator interface {
	PreservesPrimary(netip.Addr) bool
	PreservesHostOnly(netip.Addr) bool
}

func (entry *pathSockets) invalidBindings(change BindingValidator, validPrimary map[netip.Addr]bool) []int {
	var invalid []int
	for i := range entry.bindings {
		b := &entry.bindings[i]
		// TCP and mapping work can only be attached to a successful UDP bind.
		if b.udp.mux == nil {
			continue
		}
		if b.hostOnly {
			if !change.PreservesHostOnly(b.source) {
				invalid = append(invalid, i)
			}
			continue
		}
		valid, checked := validPrimary[b.source]
		if !checked {
			valid = change.PreservesPrimary(b.source)
			validPrimary[b.source] = valid
		}
		if !valid {
			invalid = append(invalid, i)
		}
	}
	return invalid
}

// A decision applies only to the ICE owner whose selected pair was checked.
// Owners without a selection follow the ordinary local binding rules.
type SelectionDecisions map[*ICEClaim]selectionDecision

type selectionDecision struct {
	source  netip.Addr
	recover bool
}

func (d SelectionDecisions) Preserve(owner *ICEClaim, source netip.Addr) {
	d[owner] = selectionDecision{source: source}
}

func (d SelectionDecisions) Recover(owner *ICEClaim) {
	d[owner] = selectionDecision{recover: true}
}

type BindingChanges struct {
	Retired, Retained, Restricted int
	Pruned                        map[*ICEClaim][]netip.Addr
	Lost                          MappingPorts
}

// MappingPorts identifies bound listeners independently of ICE ownership and
// active demand. Consume the snapshot before releasing the ports for reuse.
type MappingPorts struct {
	ports map[boundPort]struct{}
}

type boundPort struct {
	generation uint64
	local      netip.AddrPort
	tcp        bool
}

func (p MappingPorts) Empty() bool { return len(p.ports) == 0 }

func (p MappingPorts) Contains(generation uint64, local netip.AddrPort, tcp bool) bool {
	_, ok := p.ports[boundPort{generation, local, tcp}]
	return ok
}

func (p *MappingPorts) add(generation uint64, b *addressBinding) {
	if b.hostOnly || b.udp.mux == nil {
		return
	}
	if p.ports == nil {
		p.ports = make(map[boundPort]struct{})
	}
	p.ports[boundPort{generation, b.udp.address, false}] = struct{}{}
	if b.tcp.mux != nil {
		p.ports[boundPort{generation, b.tcp.address, true}] = struct{}{}
	}
}

func (p *MappingPorts) addAllocation(entry *pathSockets) {
	for i := range entry.bindings {
		p.add(entry.key.generation, &entry.bindings[i])
	}
}

// MappingPorts includes ports still held after a restricted claim retired.
// PrimaryEndpoints deliberately hides them from new discovery at that point.
func (l *Lease) MappingPorts() MappingPorts {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	var ports MappingPorts
	if !l.released {
		ports.addAllocation(l.entry)
	}
	return ports
}

func (c *BindingChanges) retire(entry *pathSockets) {
	c.Lost.addAllocation(entry)
	entry.retired = true
	c.Retired++
}

func (c BindingChanges) Changed() bool {
	return c.Retired > 0 || c.Restricted > 0 || len(c.Pruned) != 0
}

// ReconcileBindings preserves a partial allocation only when its live ICE
// owner can still use the selected socket. Negotiations need the entire set
// they advertised and queued transfers already own their donors' capacity.
func (a *Authority) ReconcileBindings(change BindingValidator, selected SelectionDecisions) BindingChanges {
	a.mu.Lock()
	defer a.mu.Unlock()
	var result BindingChanges
	// Receivers can share a source across generations. Resolve its routes
	// only once per transition and only if a socket actually bound it.
	validPrimary := make(map[netip.Addr]bool)
	for entry := range a.entries {
		if entry.closing != nil || entry.retired || entry.key.generation <= a.retiredThrough {
			continue
		}
		decision := selected[entry.owner]
		if entry.owner != nil && decision.recover {
			result.retire(entry)
			continue
		}
		invalid := entry.invalidBindings(change, validPrimary)
		if len(invalid) == 0 {
			result.Retained++
			continue
		}
		source := decision.source
		if entry.owner == nil || entry.successor != nil || !entry.bound(source) {
			result.retire(entry)
			continue
		}
		// Only the current owner can finish on a path-specific proof.
		// Revalidating it must not advance the admission plan again.
		if i := slices.IndexFunc(invalid, func(i int) bool { return entry.bindings[i].source == source }); i >= 0 {
			if !entry.owner.retireOnRelease {
				entry.owner.retireOnRelease = true
				result.Restricted++
			}
			invalid = slices.Delete(invalid, i, i+1)
		}
		result.Retained++
		if len(invalid) == 0 {
			continue
		}
		if result.Pruned == nil {
			result.Pruned = make(map[*ICEClaim][]netip.Addr)
		}
		for _, i := range invalid {
			result.Lost.add(entry.key.generation, &entry.bindings[i])
		}
		result.Pruned[entry.owner] = a.pruneLocked(entry, invalid)
		slog.Debug("direct_bindings_pruned", "generation", entry.key.generation, "session", entry.key.session,
			"path", entry.key.path, "removed", len(invalid), "remaining", len(entry.mux.endpoints))
	}
	if result.Retired > 0 {
		a.notifyLocked()
	}
	return result
}

func (entry *pathSockets) bound(source netip.Addr) bool {
	for _, b := range entry.bindings {
		if b.source == source && b.udp.mux != nil {
			return true
		}
	}
	return false
}

func (a *Authority) pruneLocked(entry *pathSockets, invalid []int) []netip.Addr {
	// Published muxes are immutable. Move the failed endpoints into their
	// own close operation so shutdown joins them and the ledgers credit
	// capacity only after I/O stops. A warm retry must bind them afresh.
	stale := &pathSockets{key: entry.key}
	sources := make([]netip.Addr, 0, len(invalid))
	for _, i := range invalid {
		b := &entry.bindings[i]
		stale.bindings = append(stale.bindings, *b)
		sources = append(sources, b.source)
		*b = addressBinding{source: b.source, hostOnly: b.hostOnly}
	}
	entry.publishUDP()
	entry.publishTCP()
	stale.publishUDP()
	stale.publishTCP()
	a.entries[stale] = struct{}{}
	a.startCloseLocked(stale)
	return sources
}

func (l *Lease) Retired() bool {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	return l.entry.retired || l.entry.key.generation <= l.authority.retiredThrough
}

// Only an unbound standby follows the latest network selection. A withdrawn
// candidate must take its old bind error with it, even if no slots are free.
func (entry *pathSockets) prepareStandby(ip netip.Addr) bool {
	for i := range entry.bindings {
		b := &entry.bindings[i]
		if !b.hostOnly {
			continue
		}
		if b.udp.mux != nil {
			return false
		}
		if b.source == ip {
			return true
		}
		entry.bindings = slices.Delete(entry.bindings, i, i+1)
		break
	}
	if !ip.IsValid() {
		return false
	}
	entry.bindings = append(entry.bindings, addressBinding{source: ip, hostOnly: true})
	return true
}

// Published muxes outlive a claim. Only their membership is copied, so healthy
// ports and any gateway mappings stay valid across serialized attempts.
func (entry *pathSockets) publishUDP() {
	mux := &Mux{endpoints: make([]*ice.UniversalUDPMuxDefault, 0, len(entry.bindings))}
	for i := range entry.bindings {
		if udp := entry.bindings[i].udp.mux; udp != nil {
			mux.endpoints = append(mux.endpoints, udp)
		}
	}
	entry.mux = mux
}

func (entry *pathSockets) publishTCP() {
	mux := &TCPMux{endpoints: make([]tcpEndpoint, 0, len(entry.bindings))}
	for i := range entry.bindings {
		if tcp := entry.bindings[i].tcp; tcp.mux != nil {
			mux.endpoints = append(mux.endpoints, tcp)
		}
	}
	// Losing the last listener restores the full initial TCP budget check.
	if len(mux.endpoints) == 0 {
		entry.tcp = nil
		return
	}
	entry.tcp = mux
}

func (entry *pathSockets) boundHostOnly() netip.Addr {
	for i := range entry.bindings {
		b := &entry.bindings[i]
		if b.hostOnly && b.udp.mux != nil {
			return b.source
		}
	}
	return netip.Addr{}
}

// HostOnly identifies the socket excluded from STUN and gateway discovery.
func (l *Lease) HostOnly() netip.Addr {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	return l.entry.boundHostOnly()
}

// PrimaryAddresses is the source set eligible for public discovery.
func (l *Lease) PrimaryAddresses() []netip.Addr {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	sources := make([]netip.Addr, 0, len(l.entry.requested.Primary))
	for i := range l.entry.bindings {
		b := &l.entry.bindings[i]
		if !b.hostOnly && b.udp.mux != nil {
			sources = append(sources, b.source)
		}
	}
	return sources
}

// TCP listeners can be missing on any subset of the usable UDP addresses.
func (l *Lease) PrimaryEndpoints() (udp, tcp []netip.AddrPort) {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	if l.unavailableLocked() != nil {
		return nil, nil
	}
	udp = make([]netip.AddrPort, 0, len(l.entry.mux.endpoints))
	tcp = make([]netip.AddrPort, 0, l.entry.tcpCount())
	for i := range l.entry.bindings {
		b := &l.entry.bindings[i]
		if b.hostOnly || b.udp.mux == nil {
			continue
		}
		udp = append(udp, b.udp.address)
		if b.tcp.mux != nil {
			tcp = append(tcp, b.tcp.address)
		}
	}
	return udp, tcp
}

func (l *Lease) Endpoints() []netip.AddrPort {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	locals := make([]netip.AddrPort, 0, len(l.entry.mux.endpoints))
	for i := range l.entry.bindings {
		b := &l.entry.bindings[i]
		if b.udp.mux != nil {
			locals = append(locals, b.udp.address)
		}
	}
	return locals
}

type BindFailure struct {
	Address netip.Addr
	Err     error
}

// BindFailures only reports attempted binds. A successful retry replaces the
// prior error for that address without discarding other failures.
func (l *Lease) BindFailures() (udp, tcp []BindFailure) {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	for i := range l.entry.bindings {
		b := &l.entry.bindings[i]
		if b.udpErr != nil {
			udp = append(udp, BindFailure{b.source, b.udpErr})
		}
		if b.tcpErr != nil {
			tcp = append(tcp, BindFailure{b.source, b.tcpErr})
		}
	}
	return udp, tcp
}
