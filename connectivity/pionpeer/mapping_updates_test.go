package pionpeer

import (
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	pion "github.com/pion/webrtc/v4"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func TestLateMappingConnectsOnOriginalICEChecklist(t *testing.T) {
	for _, protocol := range []string{"udp", "tcp"} {
		t.Run(protocol, func(t *testing.T) { testLateMapping(t, protocol) })
	}
}

func testLateMapping(t *testing.T, protocol string) {
	const address = "127.0.0.1"
	authority := socketauthority.New(socketauthority.Config{})
	t.Cleanup(func() { _ = authority.Close() })
	left := testConnection(t, testLease(t, authority, 1, address), nil, nil)
	lease := testLease(t, authority, 2, address)
	var current atomic.Pointer[MappedEndpoint]
	gathered := make(chan struct{})
	right, err := NewPeerConnection(pion.Configuration{}, AttemptConfig{
		ProtocolSessionID: lease.SessionID(), NetworkGenerationID: 1, PeerPathID: lease.PathID(), SocketLease: lease,
		allowLoopback: true,
		CurrentMappings: func() []MappedEndpoint {
			if m := current.Load(); m != nil {
				return []MappedEndpoint{*m}
			}
			return nil
		},
		Observe: func(e Event) {
			if e.Milestone == GatheringComplete {
				close(gathered)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = right.Close() })
	received := make(chan string, 1)
	right.OnDataChannel(func(channel *pion.DataChannel) {
		channel.OnMessage(func(message pion.DataChannelMessage) { received <- string(message.Data) })
	})
	mapped := make(chan pion.ICECandidateInit, 2)
	ended := make(chan struct{})
	right.OnICECandidate(func(c *pion.ICECandidate) {
		if c == nil {
			close(ended)
			return
		}
		if right.IsMappedCandidate(c.ToJSON().Candidate) {
			mapped <- c.ToJSON()
		}
	})
	channel, err := left.CreateDataChannel("evidence", nil)
	if err != nil {
		t.Fatal(err)
	}
	opened := make(chan struct{}, 1)
	channel.OnOpen(func() { opened <- struct{}{} })
	offer, err := left.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = left.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	if err = right.SetRemoteDescription(offer); err != nil {
		t.Fatal(err)
	}
	answer, err := right.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = right.SetLocalDescription(answer); err != nil {
		t.Fatal(err)
	}
	await(t, gathered)
	answer = *right.LocalDescription()
	if strings.Contains(answer.SDP, "a=end-of-candidates") {
		t.Fatal("no-STUN answer closed a live mapping window")
	}
	// The late forwarded port must be the only usable path. Neither peer
	// learns the other's untranslated host endpoints during negotiation.
	answer.SDP = withoutCandidates(answer.SDP)
	if err = left.SetRemoteDescription(answer); err != nil {
		t.Fatal(err)
	}
	mapping := lateForwarder(t, lease, protocol)
	current.Store(&mapping)
	right.RefreshMappings()
	if err = left.AddICECandidate(await(t, mapped)); err != nil {
		t.Fatal(err)
	}
	payloadHandshake{sender: left, channel: channel, opened: opened, received: received}.verify(t)
	await(t, ended)
	pair, ok := left.SelectedPair()
	if !ok || pair.Protocol != protocol || pair.RemotePort != mapping.External.Port() || right.CanTrickle() {
		t.Fatalf("wrong selected pair or trickle still enabled: %+v", pair)
	}
}

func lateForwarder(t *testing.T, lease *socketauthority.Lease, protocol string) MappedEndpoint {
	t.Helper()
	if protocol == "tcp" {
		fw, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = fw.Close() })
		local := lease.TCPEndpoints()[0]
		go proxyTCP(fw, local)
		return MappedEndpoint{Local: local, External: fw.Addr().(*net.TCPAddr).AddrPort(), Protocol: protocol}
	}
	fw, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fw.Close() })
	local := lease.Endpoints()[0]
	go forwardUDP(fw, local, nil, new(atomic.Int32))
	return MappedEndpoint{Local: local, External: fw.LocalAddr().(*net.UDPAddr).AddrPort(), Protocol: protocol}
}

func TestLiveMappingsFollowHostsAndCloseAtNomination(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		tcp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2001"), External: netip.MustParseAddrPort("203.0.113.1:5000"), Protocol: "tcp"}
		mappings := []MappedEndpoint{udp}
		peer.request.CurrentMappings = func() []MappedEndpoint { return mappings }
		var gathered, ends, discovered int
		peer.request.Observe = func(e Event) {
			switch e.Milestone {
			case GatheringComplete:
				gathered++
			case HostSTUNDiscovered:
				discovered++
			}
		}
		var advertised []*pion.ICECandidate
		peer.OnICECandidate(func(c *pion.ICECandidate) {
			if c == nil {
				ends++
				return
			}
			if peer.IsMappedCandidate(c.ToJSON().Candidate) {
				advertised = append(advertised, c)
			}
		})
		peer.RefreshMappings()
		host := lifecycleHost(2000)
		host.SDPMid, host.SDPMLineIndex = "data", 2
		peer.candidates.receive(host)
		listener := lifecycleHost(2001)
		listener.Protocol, listener.TCPType = pion.ICEProtocolTCP, "passive"
		peer.candidates.receive(listener)
		peer.candidates.receive(nil)
		synctest.Wait()
		if gathered != 1 || ends != 0 || len(advertised) != 1 || advertised[0].SDPMid != "data" || advertised[0].SDPMLineIndex != 2 {
			t.Fatalf("early mapping lost, or gathering ended trickle: %+v", advertised)
		}
		wrongBase, wrongProtocol, wrongFamily := udp, tcp, udp
		wrongBase.Local = netip.MustParseAddrPort("192.0.2.9:2000")
		wrongProtocol.Local = udp.Local
		wrongFamily.External = netip.MustParseAddrPort("[2001:db8::1]:5000")
		mappings = []MappedEndpoint{wrongBase, wrongProtocol, wrongFamily, udp, tcp, tcp}
		peer.RefreshMappings()
		peer.RefreshMappings()
		synctest.Wait()
		if len(advertised) != 2 || advertised[1].TCPType != "passive" || advertised[1].Port != tcp.External.Port() {
			t.Fatalf("mapping duplicate or wrong socket: %+v", advertised)
		}
		peer.stopTrickle()
		peer.RefreshMappings()
		synctest.Wait()
		s := peer.candidates.current
		if ends != 1 || gathered != 1 || discovered != 0 || len(advertised) != 2 || s.callback != nil || s.hosts != nil || s.seen != nil {
			t.Fatalf("ends=%d gathered=%d discovered=%d candidates=%d", ends, gathered, discovered, len(advertised))
		}
	})
}
