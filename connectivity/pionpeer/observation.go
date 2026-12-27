package pionpeer

import (
	"net/netip"
	"time"

	"github.com/pion/ice/v4"
	pion "github.com/pion/webrtc/v4"
)

const (
	HostSTUNDiscovered          = "stun_host_port_discovered"
	GatheringComplete           = "gathering_complete"
	ProviderClosed              = "provider_closed"
	SupplementalMappingRejected = "supplemental_mapping_rejected"
	SupplementalMappingClosed   = "supplemental_mapping_closed"
)

type CandidateFacts struct {
	Priority uint32
	TCPType  string
	Type     string
	Protocol string
	Address  string
	Port     uint16
	Family   string
	Origin   string
}

// Only a trusted initial or supplemental lease can grant mapped provenance.
// A STUN result with srflx syntax alone cannot claim a reserved mapping slot.
func (c *Connection) IsMappedCandidate(raw string) bool {
	candidate, err := ice.UnmarshalCandidate(raw)
	if err != nil || candidate.Port() < 1 || candidate.Port() > 65535 {
		return false
	}
	address, err := netip.ParseAddr(candidate.Address())
	if err != nil {
		return false
	}
	addrPort := netip.AddrPortFrom(address.Unmap(), uint16(candidate.Port()))
	if matchesMapping(candidate, addrPort, c.mapped) {
		return true
	}
	c.candidates.mu.Lock()
	defer c.candidates.mu.Unlock()
	return matchesMapping(candidate, addrPort, c.candidates.admittedMappings)
}

func matchesMapping(candidate ice.Candidate, addrPort netip.AddrPort, mappings []MappedEndpoint) bool {
	for _, endpoint := range mappings {
		if candidate.NetworkType().NetworkShort() != endpoint.Protocol || endpoint.External != addrPort {
			continue
		}
		if endpoint.Protocol == "tcp" {
			if candidate.Type() == ice.CandidateTypeHost && candidate.TCPType() == ice.TCPTypePassive {
				return true
			}
			continue
		}
		if candidate.Type() != ice.CandidateTypeServerReflexive {
			continue
		}
		related := candidate.RelatedAddress()
		if related != nil && related.Address == endpoint.Local.Addr().String() && related.Port == int(endpoint.Local.Port()) {
			return true
		}
	}
	return false
}

func synthesizeMappedCandidate(endpoint MappedEndpoint, sdpMid string, sdpMLineIndex uint16) (*pion.ICECandidate, bool) {
	if endpoint.Protocol == "tcp" {
		network := "tcp4"
		if endpoint.External.Addr().Is6() {
			network = "tcp6"
		}
		// Upstream pion/ice and pion/webrtc drop tcptype and resolve srflx as UDP.
		// Advertising the router-forwarded passive listener as a passive TCP host
		// candidate keeps RFC 6544 interoperability with both browsers and upstream Pion.
		iceCandidate, err := ice.NewCandidateHost(&ice.CandidateHostConfig{
			Network:   network,
			Address:   endpoint.External.Addr().String(),
			Port:      int(endpoint.External.Port()),
			Component: ice.ComponentRTP,
			TCPType:   ice.TCPTypePassive,
		})
		if err != nil {
			return nil, false
		}
		return &pion.ICECandidate{
			Foundation:    iceCandidate.Foundation(),
			Priority:      iceCandidate.Priority(),
			Address:       endpoint.External.Addr().String(),
			Protocol:      pion.ICEProtocolTCP,
			Port:          endpoint.External.Port(),
			Typ:           pion.ICECandidateTypeHost,
			Component:     ice.ComponentRTP,
			TCPType:       ice.TCPTypePassive.String(),
			SDPMid:        sdpMid,
			SDPMLineIndex: sdpMLineIndex,
		}, true
	}
	network := "udp4"
	if endpoint.External.Addr().Is6() {
		network = "udp6"
	}
	iceCandidate, err := ice.NewCandidateServerReflexive(&ice.CandidateServerReflexiveConfig{
		Network:   network,
		Address:   endpoint.External.Addr().String(),
		Port:      int(endpoint.External.Port()),
		Component: ice.ComponentRTP,
		RelAddr:   endpoint.Local.Addr().String(),
		RelPort:   int(endpoint.Local.Port()),
	})
	if err != nil {
		return nil, false
	}
	return &pion.ICECandidate{
		Foundation:     iceCandidate.Foundation(),
		Priority:       iceCandidate.Priority(),
		Address:        endpoint.External.Addr().String(),
		Protocol:       pion.ICEProtocolUDP,
		Port:           endpoint.External.Port(),
		Typ:            pion.ICECandidateTypeSrflx,
		Component:      ice.ComponentRTP,
		RelatedAddress: endpoint.Local.Addr().String(),
		RelatedPort:    endpoint.Local.Port(),
		SDPMid:         sdpMid,
		SDPMLineIndex:  sdpMLineIndex,
	}, true
}

func (c *Connection) observeSelectedPair(pair *pion.ICECandidatePair) {
	if pair != nil {
		c.stopSupplementalMappings(supplementalStopReasonSelectedPair)
	}
	if c.request.Observe == nil || pair == nil {
		return
	}
	facts := c.candidatePairFacts(pair)
	if stats, ok := c.SCTP().Transport().ICETransport().GetSelectedCandidatePairStats(); ok && stats.CurrentRoundTripTime > 0 {
		// Pion delivers changes asynchronously. A newer selection may already
		// own the stats, so match Pion's pair ID before attributing its RTT.
		if _, matches := (pion.StatsReport{stats.ID: stats}).GetICECandidatePairStats(pair); matches {
			facts.RoundTripTime = time.Duration(stats.CurrentRoundTripTime * float64(time.Second))
		}
	}
	event := c.event("selected_pair", "")
	event.Pair = &facts
	c.request.Observe(event)
}

func (c *Connection) observeCandidate(candidate *pion.ICECandidate) {
	if candidate == nil {
		c.observe(GatheringComplete, "")
		return
	}
	if c.request.Observe == nil {
		return
	}
	family := "unknown"
	if address, err := netip.ParseAddr(candidate.Address); err == nil {
		family = "ipv6"
		if address.Is4() {
			family = "ipv4"
		}
	}
	origin := "ordinary"
	if c.IsMappedCandidate(candidate.ToJSON().Candidate) {
		origin = "mapped"
	}
	event := c.event("candidate", "")
	event.Candidate = &CandidateFacts{Priority: candidate.Priority, TCPType: candidate.TCPType, Type: candidate.Typ.String(), Protocol: candidate.Protocol.String(), Address: candidate.Address, Port: candidate.Port, Family: family, Origin: origin}
	c.request.Observe(event)
}
