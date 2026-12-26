package socketauthority

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"time"

	"github.com/pion/ice/v4"
)

type udpEndpoint struct {
	address netip.AddrPort
	mux     *ice.UniversalUDPMuxDefault
}

// Fresh admissions already own their primary slots. On retry only an
// uncovered ordinary path may spend the next receiver's headroom, and
// even that path must keep its standby within the surplus.
func (a *Authority) udpBudgetLocked(entry *pathSockets, priority RecoveryPriority, missing int, needsStandby bool) (free int, allowStandby bool) {
	free = a.config.UDPCapacity - a.udpCount - a.udpReserved
	restricted := entry.mux != nil && (entry.optional || priority != OrdinaryRecovery)
	if !restricted && (!needsStandby || free <= missing) {
		return free, false
	}
	reserve := a.essentialReserveLocked()
	if entry.optional && entry.mux == nil {
		// The new path is not yet visible to essentialReserveLocked.
		reserve = max(reserve, entry.requested.admissionCost())
	}
	surplus := free - reserve
	if restricted {
		free = surplus
	}
	return free, needsStandby && surplus > missing
}

func (entry *pathSockets) primaryUDPCount() int {
	count := 0
	for i := range entry.bindings {
		b := &entry.bindings[i]
		if !b.hostOnly && b.udp.mux != nil {
			count++
		}
	}
	return count
}

func (a *Authority) bindUDPLocked(entry *pathSockets, hostOnly netip.Addr, priority RecoveryPriority) error {
	// A reservation may have gained an ICE owner while admission was queued.
	if entry.owner != nil {
		return nil
	}
	needsStandby := entry.prepareStandby(hostOnly)
	missing := len(entry.requested.Primary) - entry.primaryUDPCount()
	if missing == 0 && !needsStandby {
		return nil
	}
	fresh := entry.mux == nil
	free, allowStandby := a.udpBudgetLocked(entry, priority, missing, needsStandby)
	added := 0
	var causes []error
	for i := range entry.bindings {
		if added >= free {
			break
		}
		b := &entry.bindings[i]
		if b.udp.mux != nil {
			continue
		}
		// Only the first bind can need a LAN fallback when all primaries fail.
		// A retry already has a usable socket and must preserve every missing slot.
		if b.hostOnly && !allowStandby && (!fresh || added > 0) {
			continue
		}
		b.udp, b.udpErr = a.listenUDP(b.source)
		if b.udpErr != nil {
			slog.Debug("udp_bind_skipped", "generation", entry.key.generation, "path", entry.key.path,
				"source", b.source, "host_only", b.hostOnly, "error", b.udpErr)
			causes = append(causes, b.udpErr)
			continue
		}
		added++
	}
	if added > 0 {
		entry.publishUDP()
		a.udpCount += added
		if !fresh {
			slog.Debug("udp_endpoints_recovered", "generation", entry.key.generation, "path", entry.key.path,
				"recovered", added, "primary_bound", entry.primaryUDPCount(), "primary_requested", len(entry.requested.Primary),
				"standby_recovered", needsStandby && entry.boundHostOnly().IsValid())
		}
	}
	if entry.mux == nil {
		return errors.Join(causes...)
	}
	return nil
}

func (a *Authority) listenUDP(ip netip.Addr) (udpEndpoint, error) {
	network := "udp6"
	if ip.Is4() {
		network = "udp4"
	}
	conn, err := a.config.ListenPacket(network, net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		return udpEndpoint{}, fmt.Errorf("allocate %s endpoint: %w", network, err)
	}
	local, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		_ = conn.Close()
		return udpEndpoint{}, errors.New("UDP socket address is not a UDP address")
	}
	mux := ice.NewUniversalUDPMuxDefault(ice.UniversalUDPMuxParams{
		UDPConn: conn,
		Logger:  newUDPMuxLogger(),
		// A fresh attempt must observe the current NAT binding even on coarse clocks.
		XORMappedAddrCacheTTL: -time.Nanosecond,
	})
	return udpEndpoint{address: local.AddrPort(), mux: mux}, nil
}
