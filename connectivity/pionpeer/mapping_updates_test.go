package pionpeer

import (
	"context"
	"net"
	"net/netip"
	"slices"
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
	closedWindow := make(chan struct{}, 1)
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
			switch e.Milestone {
			case GatheringComplete:
				close(gathered)
			case SupplementalMappingClosed:
				select {
				case closedWindow <- struct{}{}:
				default:
				}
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
	gatheringEnded := make(chan struct{})
	right.OnICECandidate(func(c *pion.ICECandidate) {
		if c == nil {
			close(gatheringEnded)
		}
	})
	mapped := make(chan pion.ICECandidateInit, 2)
	right.OnSupplementalCandidate(func(c *pion.ICECandidate) {
		if c != nil && right.IsMappedCandidate(c.ToJSON().Candidate) {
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
	// OnICECandidate(nil) must still settle at gathering completion rather than
	// hanging on ICE nomination when CurrentMappings is configured.
	await(t, gathered)
	await(t, gatheringEnded)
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
	advertised := await(t, mapped)
	if err = left.AddICECandidate(advertised); err != nil {
		t.Fatal(err)
	}
	payloadHandshake{sender: left, channel: channel, opened: opened, received: received}.verify(t)
	await(t, closedWindow)
	pair, ok := left.SelectedPair()
	if !ok || pair.Protocol != protocol || pair.RemotePort != mapping.External.Port() {
		t.Fatalf("wrong selected pair: %+v", pair)
	}
	// Supplemental mapping provenance must remain consistent after nomination.
	if !right.IsMappedCandidate(advertised.Candidate) {
		t.Fatal("supplemental mapping lost mapped provenance after nomination")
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

func TestSupplementalMappingsPreserveGatheringAndNormalize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		tcp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2001"), External: netip.MustParseAddrPort("203.0.113.1:5000"), Protocol: "tcp"}
		// Exercise normalization parity: empty protocol defaults to "udp" and IPv4-in-IPv6 unmaps.
		unnormalizedUDP := MappedEndpoint{
			Local:    netip.MustParseAddrPort("[::ffff:192.0.2.2]:2000"),
			External: netip.MustParseAddrPort("[::ffff:203.0.113.1]:4000"),
		}
		mappings := []MappedEndpoint{unnormalizedUDP}
		peer.request.CurrentMappings = func() []MappedEndpoint { return mappings }
		var gathered, discovered, rejected, closedEvents, candidateObs int
		peer.request.Observe = func(e Event) {
			switch e.Milestone {
			case GatheringComplete:
				gathered++
			case HostSTUNDiscovered:
				discovered++
			case SupplementalMappingRejected:
				rejected++
			case SupplementalMappingClosed:
				closedEvents++
			case "candidate":
				candidateObs++
			}
		}
		var primaryEnds int
		peer.OnICECandidate(func(c *pion.ICECandidate) {
			if c == nil {
				primaryEnds++
			}
		})
		var advertised []*pion.ICECandidate
		peer.OnSupplementalCandidate(func(c *pion.ICECandidate) {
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
		if gathered != 1 || primaryEnds != 1 || len(advertised) != 1 || advertised[0].SDPMid != "data" || advertised[0].SDPMLineIndex != 2 {
			t.Fatalf("gathering end or early supplemental mapping broken: gathered=%d primaryEnds=%d advertised=%+v", gathered, primaryEnds, advertised)
		}
		wrongBase, wrongProtocol, wrongFamily := udp, tcp, udp
		wrongBase.Local = netip.MustParseAddrPort("192.0.2.9:2000")
		wrongProtocol.Local = udp.Local
		wrongFamily.External = netip.MustParseAddrPort("[2001:db8::1]:5000")
		mappings = []MappedEndpoint{wrongBase, wrongProtocol, wrongFamily, udp, tcp, tcp}
		peer.RefreshMappings()
		peer.RefreshMappings()
		synctest.Wait()
		if len(advertised) != 2 || advertised[1].TCPType != "passive" || advertised[1].Port != tcp.External.Port() || rejected != 3 {
			t.Fatalf("mapping duplicate, wrong socket, or missing rejection observation: advertised=%+v rejected=%d", advertised, rejected)
		}
		obsBeforeStop := candidateObs
		peer.stopSupplementalMappings(supplementalStopReasonSelectedPair)
		extra := MappedEndpoint{Local: udp.Local, External: netip.MustParseAddrPort("203.0.113.1:6000"), Protocol: "udp"}
		mappings = []MappedEndpoint{extra}
		peer.RefreshMappings()
		synctest.Wait()
		d := &peer.candidates
		if closedEvents != 1 || gathered != 1 || discovered != 0 || len(advertised) != 2 || candidateObs != obsBeforeStop ||
			d.supplementalCallback != nil || d.hosts != nil || d.deliveredInitialMappings != nil {
			t.Fatalf("post-stop state mismatch: closed=%d gathered=%d discovered=%d candidates=%d obs=%d/%d",
				closedEvents, gathered, discovered, len(advertised), candidateObs, obsBeforeStop)
		}
		for _, cand := range advertised {
			if !peer.IsMappedCandidate(cand.ToJSON().Candidate) {
				t.Fatalf("IsMappedCandidate lost provenance after stop for %v", cand)
			}
		}
	})
}

func TestSupplementalMappingsSurviveOnICECandidateReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		var mappings []MappedEndpoint
		peer.request.CurrentMappings = func() []MappedEndpoint { return mappings }
		var primaryEnds, replacedEnds int
		peer.OnICECandidate(func(c *pion.ICECandidate) {
			if c == nil {
				primaryEnds++
			}
		})
		var got []uint16
		peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })
		peer.candidates.receive(lifecycleHost(2000))
		synctest.Wait()
		// Replacing OnICECandidate after a host was gathered must not discard captured hosts.
		peer.OnICECandidate(func(c *pion.ICECandidate) {
			if c == nil {
				replacedEnds++
			}
		})
		peer.candidates.receive(nil)
		synctest.Wait()
		if primaryEnds != 0 || replacedEnds != 1 {
			t.Fatalf("OnICECandidate handoff broke gathering end: primary=%d replaced=%d", primaryEnds, replacedEnds)
		}
		mappings = []MappedEndpoint{udp}
		peer.RefreshMappings()
		synctest.Wait()
		if !slices.Equal(got, []uint16{4000}) {
			t.Fatalf("supplemental mapping lost after OnICECandidate replacement: %v", got)
		}
	})
}

func TestSupplementalCallbackInstalledAfterGatheringReceivesReadyMappings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp} }
		// Gather while OnICECandidate has nil callback (the constructor default).
		peer.OnICECandidate(nil)
		peer.candidates.receive(lifecycleHost(2000))
		peer.candidates.receive(nil)
		synctest.Wait()
		var got []uint16
		peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })
		synctest.Wait()
		if !slices.Equal(got, []uint16{4000}) {
			t.Fatalf("late OnSupplementalCandidate missed already-ready mapping: %v", got)
		}
	})
}

func TestMidGatheringRefreshDefersPendingHostsAndSkipsDisabledTCP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		tcp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2001"), External: netip.MustParseAddrPort("203.0.113.1:5000"), Protocol: "tcp"}
		peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp, tcp} }
		var rejected int
		peer.request.Observe = func(e Event) {
			if e.Milestone == SupplementalMappingRejected {
				rejected++
			}
		}
		var got []uint16
		peer.OnICECandidate(func(*pion.ICECandidate) {})
		peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })

		// Only the UDP host has arrived; refreshing now must emit UDP immediately
		// without falsely rejecting the pending passive TCP host.
		peer.candidates.receive(lifecycleHost(2000))
		synctest.Wait()
		peer.RefreshMappings()
		synctest.Wait()
		if !slices.Equal(got, []uint16{4000}) || rejected != 0 {
			t.Fatalf("mid-gathering refresh misbehaved: got=%v rejected=%d", got, rejected)
		}

		// Once the passive TCP host arrives and gathering ends, TCP is delivered cleanly.
		listener := lifecycleHost(2001)
		listener.Protocol, listener.TCPType = pion.ICEProtocolTCP, "passive"
		peer.candidates.receive(listener)
		peer.candidates.receive(nil)
		synctest.Wait()
		if !slices.Equal(got, []uint16{4000, 5000}) || rejected != 0 {
			t.Fatalf("post-gathering reconciliation failed: got=%v rejected=%d", got, rejected)
		}

		// Disabled TCP skips supplemental TCP mappings without emitting rejections.
		tcpOff := lifecyclePeer(t, nil)
		tcpOff.tcpDisabled = true
		tcpOff.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{tcp} }
		var tcpOffRejected, tcpOffGot int
		tcpOff.request.Observe = func(e Event) {
			if e.Milestone == SupplementalMappingRejected {
				tcpOffRejected++
			}
		}
		tcpOff.OnICECandidate(func(*pion.ICECandidate) {})
		tcpOff.OnSupplementalCandidate(func(*pion.ICECandidate) { tcpOffGot++ })
		tcpOff.candidates.receive(lifecycleHost(2000))
		tcpOff.candidates.receive(nil)
		synctest.Wait()
		if tcpOffGot != 0 || tcpOffRejected != 0 {
			t.Fatalf("disabled TCP emitted or rejected supplemental TCP mapping: got=%d rejected=%d", tcpOffGot, tcpOffRejected)
		}
	})
}

func TestLocalDescriptionRequiresSupplementalConsumerToStripEndOfCandidates(t *testing.T) {
	authority := socketauthority.New(socketauthority.Config{})
	t.Cleanup(func() { _ = authority.Close() })
	lease := testLease(t, authority, 1, "127.0.0.1")
	conn, err := NewPeerConnection(pion.Configuration{}, AttemptConfig{
		ProtocolSessionID:   lease.SessionID(),
		NetworkGenerationID: lease.GenerationID(),
		PeerPathID:          lease.PathID(),
		SocketLease:         lease,
		allowLoopback:       true,
		CurrentMappings:     func() []MappedEndpoint { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.CreateDataChannel("sdp", nil); err != nil {
		t.Fatal(err)
	}
	offer, err := conn.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := pion.GatheringCompletePromise(conn.PeerConnection)
	if err := conn.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	await(t, gathered)
	if !strings.Contains(conn.LocalDescription().SDP, "a=end-of-candidates") {
		t.Fatal("LocalDescription stripped a=end-of-candidates without a supplemental consumer")
	}
	conn.OnSupplementalCandidate(func(*pion.ICECandidate) {})
	if strings.Contains(conn.LocalDescription().SDP, "a=end-of-candidates") {
		t.Fatal("LocalDescription kept a=end-of-candidates with an active supplemental consumer")
	}
	conn.stopSupplementalMappings(supplementalStopReasonSelectedPair)
	if !strings.Contains(conn.LocalDescription().SDP, "a=end-of-candidates") {
		t.Fatal("LocalDescription stripped a=end-of-candidates after supplemental mappings stopped")
	}
}

func TestStopDuringSupplementalObservationSuppressesCallbackAndOrdersProviderClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := lifecyclePeer(t, nil)
		udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
		peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp} }
		var milestones []string
		peer.request.Observe = func(e Event) {
			milestones = append(milestones, e.Milestone)
			if e.Milestone == "candidate" && e.Candidate != nil && e.Candidate.Origin == "mapped" {
				// Stop supplemental delivery and close while observing the mapped candidate:
				// ProviderClosed must wait until the active observation unwinds.
				peer.stopSupplementalMappings(supplementalStopReasonSelectedPair)
				_ = peer.Close()
			}
		}
		var delivered int
		peer.OnICECandidate(func(*pion.ICECandidate) {})
		peer.OnSupplementalCandidate(func(*pion.ICECandidate) { delivered++ })
		peer.candidates.receive(lifecycleHost(2000))
		peer.candidates.receive(nil)
		synctest.Wait()
		if delivered != 0 {
			t.Fatalf("supplemental callback fired after stop during observation: %d", delivered)
		}
		closedIdx := slices.Index(milestones, SupplementalMappingClosed)
		providerClosedIdx := slices.Index(milestones, ProviderClosed)
		if closedIdx < 0 || providerClosedIdx < 0 || providerClosedIdx < closedIdx {
			t.Fatalf("unexpected terminal milestone order: %v", milestones)
		}
		// Stopped connection must never admit further mappings into admittedMappings.
		extra := MappedEndpoint{Local: udp.Local, External: netip.MustParseAddrPort("203.0.113.1:4001"), Protocol: "udp"}
		cand, ok := synthesizeMappedCandidate(extra, "", 0)
		if !ok {
			t.Fatal("failed to synthesize candidate")
		}
		if peer.deliverSupplementalMapping(extra, cand) {
			t.Fatal("deliverSupplementalMapping succeeded after stop")
		}
		if peer.IsMappedCandidate(cand.ToJSON().Candidate) {
			t.Fatal("unobserved mapping leaked into admittedMappings after stop")
		}
	})
}

func TestOnICECandidateHandoffPreservesSupplementalState(t *testing.T) {
	udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
	tcp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2001"), External: netip.MustParseAddrPort("203.0.113.1:5000"), Protocol: "tcp"}
	unmatched := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.9:2000"), External: netip.MustParseAddrPort("203.0.113.1:6000"), Protocol: "udp"}

	t.Run("undrained gathering end", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peer := lifecyclePeer(t, nil)
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp, tcp, unmatched} }
			var rejected []string
			peer.request.Observe = func(e Event) {
				if e.Milestone == SupplementalMappingRejected {
					rejected = append(rejected, e.State)
				}
			}
			entered, leave := make(chan struct{}), make(chan struct{})
			peer.OnICECandidate(func(*pion.ICECandidate) {
				close(entered)
				<-leave
			})
			var got []uint16
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })

			peer.candidates.receive(lifecycleHost(2000))
			<-entered
			listener := lifecycleHost(2001)
			listener.Protocol, listener.TCPType = pion.ICEProtocolTCP, "passive"
			peer.candidates.receive(listener)
			peer.candidates.receive(nil)

			var nextEnds int
			var portsAtEnd []uint16
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c == nil {
					nextEnds++
					portsAtEnd = slices.Clone(got)
				}
			})
			close(leave)
			synctest.Wait()

			if !slices.Equal(got, []uint16{4000, 5000}) || !slices.Equal(portsAtEnd, []uint16{4000, 5000}) {
				t.Fatalf("handoff missed queued host or post-gathering refresh: got=%v atEnd=%v", got, portsAtEnd)
			}
			if nextEnds != 1 || !peer.candidates.hostsComplete || !slices.Equal(rejected, []string{supplementalRejectUnmatchedHost}) {
				t.Fatalf("post-handoff state mismatch: nextEnds=%d hostsComplete=%v rejected=%v",
					nextEnds, peer.candidates.hostsComplete, rejected)
			}
		})
	})

	t.Run("after drained gathering end during STUN", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
			peer := lifecyclePeer(t, lifecycleProbe(func(ctx context.Context, _ netip.AddrPort) (netip.AddrPort, error) {
				close(started)
				<-ctx.Done()
				close(canceled)
				<-release
				return netip.AddrPort{}, ctx.Err()
			}))
			var mappingCalls int
			peer.request.CurrentMappings = func() []MappedEndpoint {
				mappingCalls++
				return []MappedEndpoint{udp, unmatched}
			}
			var rejected []string
			peer.request.Observe = func(e Event) {
				if e.Milestone == SupplementalMappingRejected {
					rejected = append(rejected, e.State)
				}
			}
			peer.OnICECandidate(func(*pion.ICECandidate) {})
			var got []uint16
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })

			peer.candidates.receive(lifecycleHost(2000))
			<-started
			peer.candidates.receive(nil)
			synctest.Wait()
			if mappingCalls != 1 || !slices.Equal(got, []uint16{4000}) || !slices.Equal(rejected, []string{supplementalRejectUnmatchedHost}) {
				t.Fatalf("initial post-gathering refresh mismatch: calls=%d got=%v rejected=%v", mappingCalls, got, rejected)
			}

			var nextEnds int
			go peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c == nil {
					nextEnds++
				}
			})
			<-canceled
			close(release)
			synctest.Wait()

			if nextEnds != 1 || mappingCalls != 1 || !slices.Equal(rejected, []string{supplementalRejectUnmatchedHost}) {
				t.Fatalf("STUN handoff duplicated post-gathering refresh: nextEnds=%d calls=%d rejected=%v",
					nextEnds, mappingCalls, rejected)
			}
		})
	})

	t.Run("mid-gathering undrained host", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			peer := lifecyclePeer(t, nil)
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp, tcp, unmatched} }
			var rejected []string
			peer.request.Observe = func(e Event) {
				if e.Milestone == SupplementalMappingRejected {
					rejected = append(rejected, e.State)
				}
			}
			entered, leave := make(chan struct{}), make(chan struct{})
			peer.OnICECandidate(func(*pion.ICECandidate) {
				close(entered)
				<-leave
			})
			var got []uint16
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) { got = append(got, c.Port) })

			peer.candidates.receive(lifecycleHost(2000))
			<-entered
			listener := lifecycleHost(2001)
			listener.Protocol, listener.TCPType = pion.ICEProtocolTCP, "passive"
			peer.candidates.receive(listener)

			var nextEnds int
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c == nil {
					nextEnds++
				}
			})
			close(leave)
			synctest.Wait()

			peer.RefreshMappings()
			synctest.Wait()
			if !slices.Equal(got, []uint16{4000, 5000}) || len(rejected) != 0 || peer.candidates.hostsComplete {
				t.Fatalf("mid-gathering handoff lost host or flipped hostsComplete early: got=%v rejected=%v hostsComplete=%v",
					got, rejected, peer.candidates.hostsComplete)
			}

			peer.candidates.receive(nil)
			synctest.Wait()
			if nextEnds != 1 || !peer.candidates.hostsComplete || !slices.Equal(rejected, []string{supplementalRejectUnmatchedHost}) {
				t.Fatalf("gathering completion after handoff failed: nextEnds=%d hostsComplete=%v rejected=%v",
					nextEnds, peer.candidates.hostsComplete, rejected)
			}
		})
	})
}

func TestSameTupleSTUNAllowsSupplementalProvenanceUpgradeAndReverseDedup(t *testing.T) {
	t.Run("stun_before_supplemental", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			external := netip.MustParseAddrPort("203.0.113.1:4000")
			udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: external, Protocol: "udp"}
			peer := lifecyclePeer(t, lifecycleProbe(func(context.Context, netip.AddrPort) (netip.AddrPort, error) {
				return external, nil
			}))
			var mappings []MappedEndpoint
			peer.request.CurrentMappings = func() []MappedEndpoint { return mappings }
			var srflxOrigins []string
			peer.request.Observe = func(e Event) {
				if e.Milestone == "candidate" && e.Candidate != nil && e.Candidate.Type == "srflx" {
					srflxOrigins = append(srflxOrigins, e.Candidate.Origin)
				}
			}
			var primarySrflx []bool
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c != nil && c.Typ == pion.ICECandidateTypeSrflx {
					primarySrflx = append(primarySrflx, peer.IsMappedCandidate(c.ToJSON().Candidate))
				}
			})
			var supplemental []*pion.ICECandidate
			var supplementalMapped []bool
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) {
				supplemental = append(supplemental, c)
				supplementalMapped = append(supplementalMapped, peer.IsMappedCandidate(c.ToJSON().Candidate))
			})

			peer.candidates.receive(lifecycleHost(2000))
			peer.candidates.receive(nil)
			synctest.Wait()
			if !slices.Equal(primarySrflx, []bool{false}) || len(supplemental) != 0 {
				t.Fatalf("ordinary STUN result misclassified or leaked: primary=%v supplemental=%v", primarySrflx, supplemental)
			}

			// A later trusted gateway lease for the same tuple must upgrade provenance
			// and deliver via OnSupplementalCandidate without duplicating on re-refresh.
			mappings = []MappedEndpoint{udp}
			peer.RefreshMappings()
			peer.RefreshMappings()
			synctest.Wait()
			if len(supplemental) != 1 || !slices.Equal(supplementalMapped, []bool{true}) || !slices.Equal(srflxOrigins, []string{"ordinary", "mapped"}) {
				t.Fatalf("supplemental upgrade failed: supplemental=%d mapped=%v origins=%v", len(supplemental), supplementalMapped, srflxOrigins)
			}
			peer.stopSupplementalMappings(supplementalStopReasonSelectedPair)
			if !peer.IsMappedCandidate(supplemental[0].ToJSON().Candidate) {
				t.Fatal("upgraded supplemental mapping lost provenance after stop")
			}
		})
	})

	t.Run("supplemental_before_stun", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			external := netip.MustParseAddrPort("203.0.113.1:4000")
			udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: external, Protocol: "udp"}
			releaseSTUN := make(chan struct{})
			peer := lifecyclePeer(t, lifecycleProbe(func(ctx context.Context, _ netip.AddrPort) (netip.AddrPort, error) {
				select {
				case <-ctx.Done():
					return netip.AddrPort{}, ctx.Err()
				case <-releaseSTUN:
					return external, nil
				}
			}))
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp} }
			var discovered int
			peer.request.Observe = func(e Event) {
				if e.Milestone == HostSTUNDiscovered {
					discovered++
				}
			}
			var primarySrflx, supplementalGot int
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c != nil && c.Typ == pion.ICECandidateTypeSrflx {
					primarySrflx++
				}
			})
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) {
				if c != nil && peer.IsMappedCandidate(c.ToJSON().Candidate) {
					supplementalGot++
				}
			})

			peer.candidates.receive(lifecycleHost(2000))
			synctest.Wait()
			peer.RefreshMappings()
			synctest.Wait()
			if supplementalGot != 1 || primarySrflx != 0 {
				t.Fatalf("supplemental did not precede STUN: supplemental=%d primarySrflx=%d", supplementalGot, primarySrflx)
			}
			close(releaseSTUN)
			peer.candidates.receive(nil)
			synctest.Wait()
			if discovered != 1 || primarySrflx != 0 || supplementalGot != 1 {
				t.Fatalf("late matching STUN lost accounting or duplicated emission: discovered=%d primarySrflx=%d supplemental=%d",
					discovered, primarySrflx, supplementalGot)
			}
		})
	})

	t.Run("delivered_initial_mapping_suppresses_supplemental", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
			peer := lifecyclePeer(t, nil)
			peer.mapped = []MappedEndpoint{udp}
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp} }
			var primarySrflx, supplementalGot int
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c != nil && c.Typ == pion.ICECandidateTypeSrflx && peer.IsMappedCandidate(c.ToJSON().Candidate) {
					primarySrflx++
				}
			})
			peer.OnSupplementalCandidate(func(*pion.ICECandidate) { supplementalGot++ })

			peer.candidates.receive(lifecycleHost(2000))
			peer.candidates.receive(nil)
			synctest.Wait()
			peer.RefreshMappings()
			synctest.Wait()
			if primarySrflx != 1 || supplementalGot != 0 {
				t.Fatalf("initial delivered lease was lost or duplicated: primary=%d supplemental=%d", primarySrflx, supplementalGot)
			}
			peer.stopSupplementalMappings(supplementalStopReasonSelectedPair)
			if peer.candidates.deliveredInitialMappings != nil {
				t.Fatal("deliveredInitialMappings was not cleared on stop")
			}
		})
	})
}

func TestNilOrRevokedPrimaryCallbackDoesNotConsumeSupplementalDelivery(t *testing.T) {
	t.Run("nil_callback_with_initial_mapped_and_stun", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			udp1 := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
			udp2 := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2001"), External: netip.MustParseAddrPort("203.0.113.1:4001"), Protocol: "udp"}
			peer := lifecyclePeer(t, lifecycleProbe(func(_ context.Context, local netip.AddrPort) (netip.AddrPort, error) {
				if local.Port() == 2001 {
					return udp2.External, nil
				}
				return udp1.External, nil
			}))
			peer.mapped = []MappedEndpoint{udp1}
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp1, udp2} }

			// Gather while OnICECandidate still holds the constructor's nil callback.
			peer.OnICECandidate(nil)
			peer.candidates.receive(lifecycleHost(2000))
			peer.candidates.receive(lifecycleHost(2001))
			peer.candidates.receive(nil)
			synctest.Wait()

			var got []uint16
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) {
				if c != nil && peer.IsMappedCandidate(c.ToJSON().Candidate) {
					got = append(got, c.Port)
				}
			})
			synctest.Wait()
			peer.RefreshMappings()
			synctest.Wait()
			if !slices.Equal(got, []uint16{4000, 4001}) {
				t.Fatalf("late OnSupplementalCandidate missed or duplicated mappings after nil primary callback: %v", got)
			}
		})
	})

	t.Run("observer_revoked_primary_callback_with_initial_mapped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			udp := MappedEndpoint{Local: netip.MustParseAddrPort("192.0.2.2:2000"), External: netip.MustParseAddrPort("203.0.113.1:4000"), Protocol: "udp"}
			peer := lifecyclePeer(t, nil)
			peer.mapped = []MappedEndpoint{udp}
			peer.request.CurrentMappings = func() []MappedEndpoint { return []MappedEndpoint{udp} }
			revoked := false
			peer.request.Observe = func(e Event) {
				if !revoked && e.Milestone == "candidate" && e.Candidate != nil && e.Candidate.Type == "srflx" {
					revoked = true
					peer.OnICECandidate(func(*pion.ICECandidate) {})
				}
			}
			var primarySrflx int
			peer.OnICECandidate(func(c *pion.ICECandidate) {
				if c != nil && c.Typ == pion.ICECandidateTypeSrflx {
					primarySrflx++
				}
			})
			var supplemental []uint16
			peer.OnSupplementalCandidate(func(c *pion.ICECandidate) {
				if c != nil && peer.IsMappedCandidate(c.ToJSON().Candidate) {
					supplemental = append(supplemental, c.Port)
				}
			})

			peer.candidates.receive(lifecycleHost(2000))
			peer.candidates.receive(nil)
			synctest.Wait()
			if !revoked || primarySrflx != 0 || !slices.Equal(supplemental, []uint16{4000}) {
				t.Fatalf("revoked initial mapping not recovered by supplemental stream: revoked=%v primary=%d supplemental=%v",
					revoked, primarySrflx, supplemental)
			}
		})
	})
}
