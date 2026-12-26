package socketauthority

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/pion/ice/v4"
)

// BindFailure preserves local diagnostic evidence even when another
// address made the allocation usable. An unattempted standby has no error.
type BindFailure struct {
	Address netip.Addr
	Err     error
}

func (l *Lease) BindFailures() (udp, tcp []BindFailure) {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	for _, ip := range l.entry.bound.addresses() {
		if err := l.entry.tcpBindings[ip].err; err != nil {
			tcp = append(tcp, BindFailure{ip, err})
		}
	}
	return slices.Clone(l.entry.udpFailures), tcp
}

// PrimaryAddresses is the source set eligible for public discovery.
func (l *Lease) PrimaryAddresses() []netip.Addr {
	l.authority.mu.Lock()
	defer l.authority.mu.Unlock()
	return slices.Clone(l.entry.bound.Primary)
}

func (a *Authority) listenUDP(entry *pathSockets, ip netip.Addr) (*ice.UniversalUDPMuxDefault, error) {
	network := "udp6"
	if ip.Is4() {
		network = "udp4"
	}
	conn, err := a.config.ListenPacket(network, net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		slog.Debug("udp_bind_skipped", "generation", entry.key.generation, "path", entry.key.path,
			"network", network, "host_only", ip == entry.requested.HostOnly, "error", err)
		return nil, fmt.Errorf("allocate %s endpoint: %w", network, err)
	}
	return ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{
		UDPConn: conn,
		Logger:  newUDPMuxLogger(),
		// A fresh attempt must observe the current NAT binding even on coarse clocks.
		XORMappedAddrCacheTTL: -time.Nanosecond,
	}), nil
}

func (a *Authority) bindUDP(entry *pathSockets, capacity int) error {
	plan := entry.requested
	entry.mux = &Mux{}
	entry.bound.Primary = make([]netip.Addr, 0, len(plan.Primary))
	bind := func(ip netip.Addr) bool {
		endpoint, err := a.listenUDP(entry, ip)
		if err != nil {
			entry.udpFailures = append(entry.udpFailures, BindFailure{ip, err})
			return false
		}
		entry.mux.endpoints = append(entry.mux.endpoints, endpoint)
		return true
	}
	for _, ip := range plan.Primary {
		if bind(ip) {
			entry.bound.Primary = append(entry.bound.Primary, ip)
		}
	}
	if plan.HostOnly.IsValid() && len(entry.bound.Primary) < capacity && bind(plan.HostOnly) {
		entry.bound.HostOnly = plan.HostOnly
	}
	if len(entry.mux.endpoints) != 0 {
		return nil
	}
	var causes []error
	for _, failure := range entry.udpFailures {
		causes = append(causes, failure.Err)
	}
	return errors.Join(causes...)
}

// A serialized retry is already rate limited by admission. Revisit only
// missing primaries, without waiting for capacity or disturbing the ports
// behind live mappings. A reservation may have gained an ICE owner meanwhile.
func (a *Authority) recoverUDPLocked(entry *pathSockets) {
	if entry.owner != iceUnclaimed || len(entry.bound.Primary) == len(entry.requested.Primary) {
		return
	}
	free := a.config.UDPCapacity - a.udpCount - a.udpReserved - a.essentialReserveLocked()
	if free <= 0 {
		return
	}
	before := len(entry.bound.Primary)
	remaining := entry.udpFailures[:0]
	for _, failure := range entry.udpFailures {
		ip := failure.Address
		if free == 0 || ip == entry.requested.HostOnly {
			remaining = append(remaining, failure)
			continue
		}
		endpoint, err := a.listenUDP(entry, ip)
		if err != nil {
			remaining = append(remaining, BindFailure{ip, err})
			continue
		}
		if len(entry.bound.Primary) == before {
			// Previously published muxes keep their immutable endpoint ordering.
			entry.mux = &Mux{endpoints: slices.Clone(entry.mux.endpoints)}
		}
		// Failures are in request order. Subtract still-missing predecessors
		// to insert before lower-priority ports and the optional LAN tail.
		at := slices.Index(entry.requested.Primary, ip) - len(remaining)
		entry.bound.Primary = slices.Insert(entry.bound.Primary, at, ip)
		entry.mux.endpoints = slices.Insert(entry.mux.endpoints, at, endpoint)
		a.udpCount++
		free--
	}
	clear(entry.udpFailures[len(remaining):])
	entry.udpFailures = remaining
	if recovered := len(entry.bound.Primary) - before; recovered > 0 {
		slog.Debug("udp_primary_recovered", "generation", entry.key.generation, "path", entry.key.path,
			"recovered", recovered, "bound", len(entry.bound.Primary), "requested", len(entry.requested.Primary))
	}
}
