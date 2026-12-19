package pionpeer

import (
	"net/netip"
	"slices"

	pion "github.com/pion/webrtc/v4"
)

const (
	supplementalStopReasonSelectedPair   = "selected_pair"
	supplementalStopReasonTransportError = "ice_transport_error"
	supplementalRejectUnmatchedHost      = "unmatched_host_socket"
)

type hostEndpoint struct {
	local    netip.AddrPort
	protocol string
}

// OnSupplementalCandidate registers a callback for late gateway-mapped
// candidates synthesized from already-gathered host sockets. Unlike
// OnICECandidate, this stream carries no gathering-complete nil sentinel and
// closes once ICE nominates a pair, leaves checking, or the connection closes.
func (c *Connection) OnSupplementalCandidate(callback func(*pion.ICECandidate)) {
	c.candidateMu.Lock()
	defer c.candidateMu.Unlock()
	if c.closed {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.supplementalStopped {
		return
	}
	d.supplementalCallback = callback
	if callback != nil && c.request.CurrentMappings != nil && d.current != nil && len(d.hosts) > 0 && !d.refreshQueued {
		d.refreshQueued = true
		d.enqueueLocked(candidateEvent{kind: mappingsChanged})
	}
}

// RefreshMappings is a coalesced invalidation, safe under the path owner lock.
// Only the candidate drain reads mapping facts or invokes callbacks.
func (c *Connection) RefreshMappings() {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil || d.supplementalStopped || d.refreshQueued || d.supplementalCallback == nil || len(d.hosts) == 0 {
		return
	}
	d.refreshQueued = true
	d.enqueueLocked(candidateEvent{kind: mappingsChanged})
}

func supplementalHostKey(host pion.ICECandidate) (hostEndpoint, bool) {
	if host.Typ != pion.ICECandidateTypeHost {
		return hostEndpoint{}, false
	}
	if host.Protocol != pion.ICEProtocolUDP && (host.Protocol != pion.ICEProtocolTCP || host.TCPType != "passive") {
		return hostEndpoint{}, false
	}
	ip, err := netip.ParseAddr(host.Address)
	if err != nil {
		return hostEndpoint{}, false
	}
	return hostEndpoint{local: netip.AddrPortFrom(ip.Unmap(), host.Port), protocol: host.Protocol.String()}, true
}

func (d *candidateDispatch) recordSupplementalHostLocked(key hostEndpoint, host pion.ICECandidate) {
	if d.supplementalStopped {
		return
	}
	if d.hosts == nil {
		d.hosts = make(map[hostEndpoint]pion.ICECandidate)
	}
	d.hosts[key] = host
}

// Supplemental host sockets and gathering completion belong to the connection,
// not to an individual OnICECandidate subscription. Fold undrained queue facts
// before replace clears the retired subscription's pending events so handoffs
// neither drop host sockets nor miss the post-gathering reconciliation.
func (d *candidateDispatch) preserveQueuedSupplementalLocked(conn *Connection) bool {
	if conn == nil || conn.request.CurrentMappings == nil || d.supplementalStopped {
		return false
	}
	needsRefresh := false
	for _, event := range d.queue {
		switch event.kind {
		case gatheredCandidate:
			if event.candidate != nil {
				host := *event.candidate
				if key, ok := supplementalHostKey(host); ok {
					d.recordSupplementalHostLocked(key, host)
				}
			}
		case pionGatheringEnded:
			d.hostsComplete = true
			needsRefresh = true
		}
	}
	return needsRefresh
}

func (c *Connection) recordSupplementalHost(host pion.ICECandidate) {
	if c.request.CurrentMappings == nil {
		return
	}
	key, ok := supplementalHostKey(host)
	if !ok {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	d.recordSupplementalHostLocked(key, host)
	d.mu.Unlock()
}

func (c *Connection) markSupplementalHostsComplete() {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	if !d.supplementalStopped {
		d.hostsComplete = true
	}
	d.mu.Unlock()
}

func (c *Connection) hasSupplementalConsumer() bool {
	if c.request.CurrentMappings == nil {
		return false
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current != nil && !d.supplementalStopped && d.supplementalCallback != nil
}

// hasDeliveredMapping reports whether mapping has already been delivered to an
// application callback with trusted mapped provenance, preventing duplicate
// STUN or initial emissions after a supplemental delivery.
func (c *Connection) hasDeliveredMapping(mapping MappedEndpoint) bool {
	if c.request.CurrentMappings == nil {
		return false
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.alreadyDeliveredMappingLocked(mapping)
}

// recordDeliveredInitialMapping records an initial trusted lease that actually
// reached a non-nil OnICECandidate callback so later gateway refreshes do not
// re-emit it via OnSupplementalCandidate.
func (c *Connection) recordDeliveredInitialMapping(mapping MappedEndpoint) {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	if !d.supplementalStopped {
		if d.deliveredInitialMappings == nil {
			d.deliveredInitialMappings = make(map[MappedEndpoint]bool)
		}
		d.deliveredInitialMappings[mapping] = true
	}
	d.mu.Unlock()
}

func (d *candidateDispatch) alreadyDeliveredMappingLocked(mapping MappedEndpoint) bool {
	return d.deliveredInitialMappings[mapping] || slices.Contains(d.admittedMappings, mapping)
}

func (c *Connection) refreshMappings() {
	if c.request.CurrentMappings == nil {
		return
	}
	if !c.hasSupplementalDemand() {
		return
	}
	if reason, stopped := c.supplementalStopReason(); stopped {
		c.stopSupplementalMappings(reason)
		return
	}
	mappings := c.request.CurrentMappings()
	for _, raw := range mappings {
		normalized, err := normalizeMappedEndpoint(raw)
		if err != nil {
			if !c.candidates.observeSupplemental(func() { c.observe(SupplementalMappingRejected, err.Error()) }) {
				return
			}
			continue
		}
		// Match mapAttemptEndpoints: optional passive TCP may be disabled on
		// this connection even when the path lease carries TCP endpoints.
		if normalized.Protocol == "tcp" && c.tcpDisabled {
			continue
		}
		if reason, stopped := c.supplementalStopReason(); stopped {
			c.stopSupplementalMappings(reason)
			return
		}
		host, emit, unmatched := c.prepareSupplementalEmission(normalized)
		if unmatched {
			if !c.candidates.observeSupplemental(func() { c.observe(SupplementalMappingRejected, supplementalRejectUnmatchedHost) }) {
				return
			}
			continue
		}
		if !emit {
			continue
		}
		candidate, ok := synthesizeMappedCandidate(normalized, host.SDPMid, host.SDPMLineIndex)
		if !ok {
			continue
		}
		if !c.deliverSupplementalMapping(normalized, candidate) {
			return
		}
	}
}

func (c *Connection) hasSupplementalDemand() bool {
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.current != nil && !d.supplementalStopped && d.supplementalCallback != nil && len(d.hosts) > 0
}

func (c *Connection) prepareSupplementalEmission(mapping MappedEndpoint) (pion.ICECandidate, bool, bool) {
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil || d.supplementalStopped || d.supplementalCallback == nil {
		return pion.ICECandidate{}, false, false
	}
	host, ok := d.hosts[hostEndpoint{mapping.Local, mapping.Protocol}]
	if !ok {
		// While Pion is still gathering host candidates, a sibling socket may
		// simply not have arrived yet; pionGatheringEnded reconciles once complete.
		return pion.ICECandidate{}, false, d.hostsComplete
	}
	if d.alreadyDeliveredMappingLocked(mapping) {
		return pion.ICECandidate{}, false, false
	}
	return host, true, false
}

// deliverSupplementalMapping commits mapped provenance and reserves observation
// ownership under one lock so stopSupplementalMappings/Close cannot leave an
// unobserved mapping recorded in admittedMappings.
func (c *Connection) deliverSupplementalMapping(mapping MappedEndpoint, candidate *pion.ICECandidate) bool {
	d := &c.candidates
	d.mu.Lock()
	if d.current == nil || d.supplementalStopped || d.supplementalCallback == nil {
		d.mu.Unlock()
		return false
	}
	if d.alreadyDeliveredMappingLocked(mapping) {
		d.mu.Unlock()
		return true
	}
	// Retain admitted mappings for the lifetime of Connection so IsMappedCandidate
	// stays consistent after nomination, matching initial MappedEndpoints.
	d.admittedMappings = append(d.admittedMappings, mapping)
	callback := d.supplementalCallback
	d.observing++
	d.mu.Unlock()

	c.observeCandidate(candidate)

	d.mu.Lock()
	active := d.current != nil && !d.supplementalStopped
	after := d.finishObservationLocked()
	d.mu.Unlock()
	if after != nil {
		after()
	}
	if active {
		callback(candidate)
	}
	return active
}

func (c *Connection) supplementalStopReason() (string, bool) {
	state := c.ICEConnectionState()
	switch state {
	case pion.ICEConnectionStateNew:
		// ICETransport has not started yet, so no pair can be selected and
		// calling GetSelectedCandidatePair here races upstream ICETransport.StartContext.
		return "", false
	case pion.ICEConnectionStateChecking:
		pair, err := c.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
		if err != nil {
			return supplementalStopReasonTransportError, true
		}
		if pair != nil {
			return supplementalStopReasonSelectedPair, true
		}
		return "", false
	default:
		return "ice_" + state.String(), true
	}
}

func (c *Connection) stopSupplementalMappings(reason string) {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	if d.current == nil || d.supplementalStopped {
		d.mu.Unlock()
		return
	}
	d.supplementalStopped = true
	d.supplementalCallback = nil
	d.hosts = nil
	d.hostsComplete = false
	d.deliveredInitialMappings = nil
	d.refreshQueued = false
	d.observing++
	d.mu.Unlock()
	c.observe(SupplementalMappingClosed, reason)
	d.mu.Lock()
	after := d.finishObservationLocked()
	d.mu.Unlock()
	if after != nil {
		after()
	}
}
