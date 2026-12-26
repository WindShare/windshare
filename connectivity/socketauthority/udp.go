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

// A reservation may have gained an ICE owner while admission was queued.
// Only an uncovered ordinary path can spend the opportunity kept by
// exploration. Actual reservations are unavailable to every retry.
func (a *Authority) recoverUDPLocked(entry *pathSockets, priority RecoveryPriority) {
	if entry.owner != nil || entry.primaryUDPCount() == len(entry.requested.Primary) {
		return
	}
	free := a.config.UDPCapacity - a.udpCount - a.udpReserved
	if entry.optional || priority != OrdinaryRecovery {
		free -= a.essentialReserveLocked()
	}
	if free > 0 {
		_ = a.bindUDPLocked(entry, free)
	}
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

// A standby may be the only usable LAN endpoint if every primary failed.
// Otherwise it must fit alongside the full primary set: occupying a failed
// primary's slot would force a later retry to tear down an existing port.
func (a *Authority) bindUDPLocked(entry *pathSockets, free int) error {
	fresh := entry.mux == nil
	spare := free > len(entry.requested.Primary)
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
		if b.hostOnly && (!fresh || (!spare && added > 0)) {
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
			slog.Debug("udp_primary_recovered", "generation", entry.key.generation, "path", entry.key.path,
				"recovered", added, "bound", entry.primaryUDPCount(), "requested", len(entry.requested.Primary))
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
