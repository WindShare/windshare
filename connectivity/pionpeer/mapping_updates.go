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

func (c *Connection) recordSupplementalHost(key hostEndpoint, host pion.ICECandidate) {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	if !d.supplementalStopped {
		if d.hosts == nil {
			d.hosts = make(map[hostEndpoint]pion.ICECandidate)
		}
		d.hosts[key] = host
	}
	d.mu.Unlock()
}

// claimInitialMapping prevents an initial or STUN-discovered mapping from
// duplicating an already-emitted supplemental mapping, and records it so a
// later gateway refresh will not re-emit the same translation.
func (c *Connection) claimInitialMapping(mapping MappedEndpoint) bool {
	if c.request.CurrentMappings == nil {
		return true
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.alreadyEmittedMappingLocked(mapping) {
		return false
	}
	if !d.supplementalStopped {
		if d.supplementalSeen == nil {
			d.supplementalSeen = make(map[MappedEndpoint]bool)
		}
		d.supplementalSeen[mapping] = true
	}
	return true
}

func (d *candidateDispatch) alreadyEmittedMappingLocked(mapping MappedEndpoint) bool {
	return d.supplementalSeen[mapping] || slices.Contains(d.admittedMappings, mapping)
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
		callback, admitted := c.admitSupplementalMapping(normalized)
		if !admitted {
			return
		}
		if c.candidates.observeSupplemental(func() { c.observeCandidate(candidate) }) {
			callback(candidate)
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
		return pion.ICECandidate{}, false, true
	}
	if d.alreadyEmittedMappingLocked(mapping) {
		return pion.ICECandidate{}, false, false
	}
	return host, true, false
}

func (c *Connection) admitSupplementalMapping(mapping MappedEndpoint) (func(*pion.ICECandidate), bool) {
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil || d.supplementalStopped || d.supplementalCallback == nil || d.alreadyEmittedMappingLocked(mapping) {
		return nil, false
	}
	if d.supplementalSeen == nil {
		d.supplementalSeen = make(map[MappedEndpoint]bool)
	}
	d.supplementalSeen[mapping] = true
	// Retain admitted mappings for the lifetime of Connection so IsMappedCandidate
	// stays consistent after nomination, matching initial MappedEndpoints.
	d.admittedMappings = append(d.admittedMappings, mapping)
	return d.supplementalCallback, true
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
	d.supplementalSeen = nil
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
