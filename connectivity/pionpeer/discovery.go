package pionpeer

import (
	"net/netip"

	pion "github.com/pion/webrtc/v4"

	"github.com/windshare/windshare/connectivity/hoststun"
)

type hostProbeResult struct {
	host    *pion.ICECandidate
	mapping MappedEndpoint
	found   bool
}

func (s *candidateSubscription) handle(event candidateEvent) {
	switch event.kind {
	case gatheredCandidate:
		s.gather(event.candidate)
		return
	case lateCandidate:
		// Pion pairs an active TCP host internally when a remote passive
		// candidate arrives. The SDP may already have ended wire trickle.
		s.observe(func() { s.connection.observeCandidate(event.candidate) })
		return
	case transferredTrickleEnd:
		s.endTrickle()
		return
	case mappingsChanged:
		s.connection.refreshMappings()
		return
	case hostProbeCompleted:
		s.pending--
		s.recordProbe(event.probe)
	case pionGatheringEnded:
		s.pionEnded = true
		// Mark gathered host sockets complete before reconciling mappings so
		// earlier mid-gathering refreshes do not misreport pending sockets.
		s.connection.markSupplementalHostsComplete()
		// Cover a gateway reply before callback installation or before its
		// matching host arrived, without waiting on any outstanding STUN probe.
		s.connection.refreshMappings()
	}
	if s.pionEnded && s.pending == 0 {
		if !s.profileUncertain {
			s.observe(func() { s.connection.observeCandidate(nil) })
		}
		s.endTrickle()
	}
}

func (s *candidateSubscription) emit(candidate *pion.ICECandidate) {
	if s.observe(func() { s.connection.observeCandidate(candidate) }) && s.callback != nil {
		s.callback(candidate)
	}
}

func (s *candidateSubscription) gather(candidate *pion.ICECandidate) {
	// The application owns the candidate passed to its callback. Keep a snapshot
	// for outstanding probes and for router mappings emitted after that callback.
	host := *candidate
	ip, err := netip.ParseAddr(host.Address)
	if host.Typ != pion.ICECandidateTypeHost || err != nil {
		s.emit(candidate)
		return
	}
	local := netip.AddrPortFrom(ip.Unmap(), host.Port)
	s.connection.recordSupplementalHost(host)
	// A host-only address participates in peer checks without multiplying
	// public discovery requests or holding up the end of trickle.
	if host.Protocol == pion.ICEProtocolUDP && s.connection.mux != nil &&
		(s.connection.lease == nil || local.Addr() != s.connection.lease.HostOnly()) {
		s.startProbes(local, &host)
	}
	s.emit(candidate)
	for _, mapping := range s.connection.mapped {
		if mapping.Local == local && mapping.Protocol == host.Protocol.String() {
			s.emitMapping(mapping, &host, true)
		}
	}
}

func (s *candidateSubscription) startProbes(local netip.AddrPort, host *pion.ICECandidate) {
	c := s.connection
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current != s {
		return
	}
	// Admission shares the handoff lock so Wait can never race a new probe.
	for _, server := range c.request.ICE.DiscoveryServers() {
		s.pending++
		s.probes.Go(func() {
			external, err := hoststun.Discover(s.ctx, c.mux, local, server, c.request.allowLoopback)
			result := &hostProbeResult{host: host, mapping: MappedEndpoint{Local: local, External: external, Protocol: "udp"}, found: err == nil}
			d.mu.Lock()
			if d.current == s {
				d.enqueueLocked(candidateEvent{kind: hostProbeCompleted, probe: result})
			}
			d.mu.Unlock()
		})
	}
}

func (s *candidateSubscription) recordProbe(result *hostProbeResult) {
	family := hoststun.Family(result.mapping.Local.Addr())
	if !result.found {
		s.observe(func() { s.connection.observe("stun_host_port_failed", family) })
		return
	}
	s.profileUncertain = false
	// A matching router mapping suppresses a second advertisement. STUN still
	// succeeded on this socket, and profile accounting precedes gathering completion.
	s.observe(func() { s.connection.observe(HostSTUNDiscovered, family) })
	s.emitMapping(result.mapping, result.host, false)
}

func (s *candidateSubscription) emitMapping(mapping MappedEndpoint, host *pion.ICECandidate, trusted bool) {
	if s.seen[mapping] || s.connection.hasDeliveredMapping(mapping) {
		return
	}
	candidate, ok := synthesizeMappedCandidate(mapping, host.SDPMid, host.SDPMLineIndex)
	if !ok {
		return
	}
	s.seen[mapping] = true
	if !s.observe(func() { s.connection.observeCandidate(candidate) }) || s.callback == nil {
		return
	}
	// Only trusted initial leases that actually reached a non-nil callback may
	// suppress supplemental delivery. Ordinary STUN lacks mapped provenance and
	// can be rejected when CandidateBudget reserves slots for mapped candidates,
	// while nil or revoked callbacks never delivered the lease to any consumer.
	if trusted {
		s.connection.recordDeliveredInitialMapping(mapping)
	}
	s.callback(candidate)
}
