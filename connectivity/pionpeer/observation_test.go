package pionpeer

import (
	"fmt"
	"net"
	"net/netip"
	"sync"
	"testing"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func TestSelectedReflexivePairCarriesItsLocalBase(t *testing.T) {
	var c Connection
	local := &pion.ICECandidate{Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx,
		Address: "203.0.113.1", Port: 4242, RelatedAddress: "192.0.2.1", RelatedPort: 51324}
	pair := &pion.ICECandidatePair{Local: local, Remote: &pion.ICECandidate{}}
	if got := c.candidatePairFacts(pair).LocalBase; got != netip.MustParseAddrPort("192.0.2.1:51324") {
		t.Fatal("lost selected source behind NAT", got)
	}
	local.RelatedAddress = "0.0.0.0"
	if c.candidatePairFacts(pair).LocalBase.IsValid() {
		t.Fatal("an undisclosed address cannot identify a local socket")
	}
}

func TestSelectedHostDestinationUsesOnlyUnambiguousRemoteIPs(t *testing.T) {
	var c Connection
	pair := &pion.ICECandidatePair{
		Local:  &pion.ICECandidate{Address: "192.0.2.1", Protocol: pion.ICEProtocolUDP},
		Remote: &pion.ICECandidate{Typ: pion.ICECandidateTypeHost, Address: "browser.local", Port: 5454},
	}
	observe := func(address string) {
		t.Helper()
		if !c.remoteIPs.observe(net.ParseIP(address)) {
			t.Fatal("route observation rejected a candidate")
		}
	}
	neighbor := netip.MustParseAddr("192.0.2.3")
	observe("2001:db8::3")
	if c.candidatePairFacts(pair).DestinationIP().IsValid() {
		t.Fatal("used a different address family for an unresolved host")
	}
	observe("192.0.2.3")
	observe("::ffff:192.0.2.3")
	first := c.candidatePairFacts(pair)
	if first.DestinationIP() != neighbor || first.RemoteAddress != pair.Remote.Address {
		t.Fatal("lost the resolved destination or replaced the advertised name")
	}
	observe("192.0.2.4")
	observe("192.0.2.3")
	if c.candidatePairFacts(pair).DestinationIP().IsValid() || first.DestinationIP() != neighbor {
		t.Fatal("guessed between peers or changed an earlier selection")
	}
	pair.Remote.Address = "192.0.2.4"
	if c.candidatePairFacts(pair).DestinationIP() != netip.MustParseAddr("192.0.2.4") {
		t.Fatal("an explicit destination was obscured by other candidates")
	}
	pair.Remote.Port = 0
	if c.candidatePairFacts(pair).DestinationIP().IsValid() {
		t.Fatal("incomplete pair provided route evidence")
	}
}

func TestCandidateFactsPreserveMappedProvenanceAndActualMilestones(t *testing.T) {
	authority := socketauthority.New(socketauthority.Config{})
	defer authority.Close()
	lease := testLease(t, authority, 1, "127.0.0.1")
	local := lease.Endpoints()[0]
	// Port-preserving mappings must stay distinguishable from host candidates,
	// regardless of which candidate the concurrent gatherers publish last.
	external := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.1"), local.Port())
	stunServer, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stunServer.Close()
	go serveSTUN(stunServer, nil, external.Addr().AsSlice())
	config, err := iceconfig.NewDirect([]string{"stun:" + stunServer.LocalAddr().String()})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []Event
	request := AttemptConfig{ProtocolSessionID: lease.SessionID(), NetworkGenerationID: 1, PeerPathID: lease.PathID(), SocketLease: lease, ICE: config, MappedEndpoints: []MappedEndpoint{{Local: local, External: external}},
		Observe: func(event Event) { mu.Lock(); events = append(events, event); mu.Unlock() }, allowLoopback: true}
	connection, err := NewPeerConnection(pion.Configuration{}, request)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	// Mutating the caller's slice cannot inject a late local candidate.
	request.MappedEndpoints[0].External = netip.MustParseAddrPort("203.0.113.2:45679")
	if _, err = connection.CreateDataChannel("observe", nil); err != nil {
		t.Fatal(err)
	}
	complete := make(chan struct{})
	var advertised, host string
	var srflxCount int
	connection.OnICECandidate(func(candidate *pion.ICECandidate) {
		if candidate == nil {
			close(complete)
			return
		}
		if candidate.Protocol != pion.ICEProtocolUDP {
			return
		}
		if candidate.Typ == pion.ICECandidateTypeSrflx && candidate.Address == external.Addr().String() && candidate.Port == external.Port() {
			srflxCount++
			advertised = candidate.ToJSON().Candidate
		}
		if candidate.Typ == pion.ICECandidateTypeHost && candidate.Address == local.Addr().String() && candidate.Port == local.Port() {
			host = candidate.ToJSON().Candidate
		}
	})
	offer, err := connection.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = connection.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	await(t, complete)
	if srflxCount != 1 {
		t.Fatalf("router and STUN advertised the same socket %d times", srflxCount)
	}
	if !connection.IsMappedCandidate(advertised) {
		t.Fatalf("frozen mapping not recognized: local=%s external=%s advertised=%q", local, external, advertised)
	}
	if host == "" || connection.IsMappedCandidate(host) {
		t.Fatalf("host candidate missing or acquired mapping provenance: %q", host)
	}
	if connection.IsMappedCandidate("garbage") {
		t.Fatal("malformed candidate has provenance")
	}
	ordinary := fmt.Sprintf("candidate:1 1 udp 1 %s %d typ srflx raddr 127.0.0.2 rport %d", external.Addr(), external.Port(), local.Port())
	if connection.IsMappedCandidate(ordinary) {
		t.Fatal("srflx syntax acquired mapping provenance")
	}
	connection.observeSelectedPair(&pion.ICECandidatePair{Local: &pion.ICECandidate{Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeHost, Address: "127.0.0.1", Port: local.Port()}, Remote: &pion.ICECandidate{Protocol: pion.ICEProtocolUDP, Typ: pion.ICECandidateTypeSrflx, Address: external.Addr().String(), Port: external.Port()}})
	_ = connection.Close()
	mu.Lock()
	defer mu.Unlock()
	sawMapped, sawHost, sawPair, sawClosed := false, false, false, false
	var stunSuccesses, gatheringCompletions int
	for _, event := range events {
		if event.PeerPathID != lease.PathID() || event.NetworkGenerationID != 1 || event.At.IsZero() {
			t.Fatal("lost provider identity")
		}
		if event.Candidate != nil {
			if event.Candidate.Priority == 0 {
				t.Fatalf("candidate lost its priority: %+v", event.Candidate)
			}
			if event.Candidate.Protocol == "udp" && event.Candidate.TCPType != "" {
				t.Fatalf("UDP candidate acquired TCP direction: %+v", event.Candidate)
			}
			if event.Candidate.Origin == "mapped" {
				sawMapped = true
			} else if event.Candidate.Type == "host" && event.Candidate.Protocol == "udp" {
				sawHost = true
			}
		}
		if event.Pair != nil {
			sawPair = true
		}
		switch event.Milestone {
		case HostSTUNDiscovered:
			stunSuccesses++
		case GatheringComplete:
			gatheringCompletions++
			if stunSuccesses != 1 {
				t.Fatalf("gathering completed after %d successful probes", stunSuccesses)
			}
		case "provider_closed":
			sawClosed = true
		}
	}
	if !sawMapped || !sawHost || !sawPair || !sawClosed || stunSuccesses != 1 || gatheringCompletions != 1 {
		t.Fatalf("incomplete actual provider facts: %+v", events)
	}
}

func TestOptionalTCPFailureDoesNotPreventUDPAttempt(t *testing.T) {
	authority := socketauthority.New(socketauthority.Config{UDPCapacity: 2, TCPCapacity: 1})
	defer authority.Close()
	occupied := testLease(t, authority, 2, "127.0.0.1")
	if err := occupied.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	lease := testLease(t, authority, 1, "127.0.0.1")
	var sawTCPUnavailable bool
	connection, err := NewPeerConnection(pion.Configuration{}, AttemptConfig{
		ProtocolSessionID: lease.SessionID(), NetworkGenerationID: 1, PeerPathID: lease.PathID(), SocketLease: lease,
		MappedEndpoints: []MappedEndpoint{{Local: netip.MustParseAddrPort("127.0.0.1:1"), External: netip.MustParseAddrPort("203.0.113.1:1"), Protocol: "tcp"}},
		Observe: func(event Event) {
			if event.Milestone == "tcp_unavailable" {
				sawTCPUnavailable = true
			}
		},
		allowLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if len(lease.TCPEndpoints()) != 0 {
		t.Fatal("capacity failure created listener")
	}
	if !sawTCPUnavailable {
		t.Fatal("missing tcp_unavailable observation")
	}
}
func TestMappingProtocolValidation(t *testing.T) {
	authority := socketauthority.New(socketauthority.Config{})
	defer authority.Close()
	lease := testLease(t, authority, 1, "127.0.0.1")
	request := AttemptConfig{ProtocolSessionID: lease.SessionID(), NetworkGenerationID: 1, PeerPathID: lease.PathID(), SocketLease: lease, allowLoopback: true}
	request.MappedEndpoints = []MappedEndpoint{{Local: lease.Endpoints()[0], External: netip.MustParseAddrPort("203.0.113.1:1"), Protocol: "unknown"}}
	if _, err := NewPeerConnection(pion.Configuration{}, request); err == nil {
		t.Fatal("unknown mapped protocol accepted")
	}
	request.MappedEndpoints[0].Protocol = "tcp"
	if _, err := NewPeerConnection(pion.Configuration{}, request); err == nil {
		t.Fatal("TCP mapping targeting UDP socket accepted")
	}
}
