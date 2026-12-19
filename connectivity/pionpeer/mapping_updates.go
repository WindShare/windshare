package pionpeer

import (
	"net/netip"

	pion "github.com/pion/webrtc/v4"
)

type hostEndpoint struct {
	local    netip.AddrPort
	protocol string
}

// RefreshMappings is a coalesced invalidation, safe under the path owner lock.
// Only the candidate drain reads facts or invokes callbacks.
func (c *Connection) RefreshMappings() {
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil || d.stopped || d.refreshQueued || d.trickle == trickleEnded || d.trickle == awaitingFirstCandidate {
		return
	}
	d.refreshQueued = true
	d.enqueueLocked(candidateEvent{kind: mappingsChanged})
}

func (s *candidateSubscription) refreshMappings() {
	c := s.connection
	if len(s.hosts) == 0 || !c.CanTrickle() {
		return
	}
	mappings := c.request.CurrentMappings()
	// Reuse the captured host's media identity. In particular, Pion may create
	// active TCP candidates later that cannot represent a passive listener.
	valid := make([]MappedEndpoint, 0, len(mappings))
	for _, mapping := range mappings {
		if _, ok := s.hosts[hostEndpoint{mapping.Local, mapping.Protocol}]; ok && mapping.validTranslation() {
			valid = append(valid, mapping)
		}
	}
	d := &c.candidates
	d.mu.Lock()
	if d.current != s || d.stopped {
		d.mu.Unlock()
		return
	}
	d.supplemental = valid
	d.mu.Unlock()
	for _, mapping := range valid {
		if !c.CanTrickle() {
			return
		}
		host := s.hosts[hostEndpoint{mapping.Local, mapping.Protocol}]
		s.emitMapping(mapping, &host)
	}
}

// RFC 8838 section 13 closes trickle at nomination, before DTLS or the
// DataChannel is ready. The Pion state callbacks are asynchronous, so also
// consult the transport at the point of delivery, including queued writes.
func (c *Connection) CanTrickle() bool {
	if c.request.CurrentMappings == nil {
		return true
	}
	d := &c.candidates
	d.mu.Lock()
	active := d.current != nil && !d.stopped && d.trickle != trickleEnded
	d.mu.Unlock()
	if !active {
		return false
	}
	switch c.ICEConnectionState() {
	case pion.ICEConnectionStateNew, pion.ICEConnectionStateChecking:
		pair, err := c.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
		return err == nil && pair == nil
	default:
		return false
	}
}

func (c *Connection) stopTrickle() {
	if c.request.CurrentMappings == nil {
		return
	}
	d := &c.candidates
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current == nil || d.stopped {
		return
	}
	d.stopped = true
	if d.trickle == awaitingMappingEnd {
		d.enqueueLocked(candidateEvent{kind: transferredTrickleEnd})
	}
}
