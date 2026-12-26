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
	budget := a.udpBudgetLocked(entry, priority, needsStandby)
	added := 0
	var causes []error
	for i := range entry.bindings {
		if added >= budget.limit {
			break
		}
		b := &entry.bindings[i]
		if b.udp.mux != nil {
			continue
		}
		if b.hostOnly && !budget.allowStandby(fresh, missing, added) {
			slog.Debug("udp_standby_deferred", "generation", entry.key.generation, "session", entry.key.session,
				"path", entry.key.path, "free", budget.free-added, "missing_primary", missing-added,
				"reserve", budget.reserve, "next_admission", budget.nextAdmission)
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
