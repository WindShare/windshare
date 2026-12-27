package nativepeer

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/iceconfig"
	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func TestSamePathInDifferentSessionsHasIndependentSocketOwnership(t *testing.T) {
	h := newHarness(t)
	first := request(1)
	second := first
	second.ProtocolSessionID = [16]byte{9}
	_, _ = h.native.NewPeerConnection(context.Background(), first)
	_, _ = h.native.NewPeerConnection(context.Background(), second)
	a, b := h.requests[0].SocketLease, h.requests[1].SocketLease
	if a == b || a.SessionID() == b.SessionID() || a.Endpoints()[0] == b.Endpoints()[0] {
		t.Fatal("sessions aliased a physical socket")
	}
	h.native.CloseSession(first.ProtocolSessionID)
	retained, err := b.Retain()
	if err != nil {
		t.Fatal("closing one session retired its peer", err)
	}
	_ = retained.Close()
	h.native.CloseSession(second.ProtocolSessionID)
}
func TestAddressAllocationKeepsFamiliesAndInterfacesWithinSocketLimit(t *testing.T) {
	var addresses []networkstate.Address
	for i := 1; i <= 30; i++ {
		addresses = append(addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr(fmt.Sprintf("10.0.0.%d", i))})
	}
	ipv6 := netip.MustParseAddr("2001:4860::1")
	other := netip.MustParseAddr("192.168.1.2")
	addresses = append(addresses, networkstate.Address{InterfaceIndex: 1, IP: ipv6}, networkstate.Address{InterfaceIndex: 2, IP: other}, networkstate.Address{})
	chosen := hostaddress.Select(addresses, nil)
	if len(chosen) != socketauthority.MaxAddressesPerPath || !slices.Contains(chosen, ipv6) || !slices.Contains(chosen, other) {
		t.Fatal(chosen)
	}
	if len(hostaddress.Select(nil, nil)) != 0 {
		t.Fatal("empty allocation")
	}
	loopbackOnly := []networkstate.Address{
		{InterfaceIndex: 1, IP: netip.MustParseAddr("127.0.0.1")},
		{InterfaceIndex: 1, IP: netip.MustParseAddr("::1")},
	}
	if got := hostaddress.Select(loopbackOnly, nil); len(got) != 0 {
		t.Fatalf("loopback addresses selected: %v", got)
	}
	mixed := append([]networkstate.Address{
		{InterfaceIndex: 2, IP: netip.MustParseAddr("192.168.1.10")},
		{InterfaceIndex: 3, IP: netip.MustParseAddr("10.0.0.10")},
	}, loopbackOnly...)
	if got := hostaddress.Select(mixed, nil); !slices.Equal(got, []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("10.0.0.10"),
	}) {
		t.Fatalf("loopback leaked or reordered real addresses: %v", got)
	}
}

func TestLoopbackIPv6DoesNotEnableIPv6OnlySTUNSelection(t *testing.T) {
	h := newHarness(t)
	h.monitor.state = networkstate.State{Addresses: []networkstate.Address{
		{InterfaceIndex: 1, IP: netip.MustParseAddr("127.0.0.1")},
		{InterfaceIndex: 1, IP: netip.MustParseAddr("::1")},
		{InterfaceIndex: 2, IP: netip.MustParseAddr("192.0.2.1")},
	}}
	pool, err := icepolicy.NewICEEndpointPool([]icepolicy.Endpoint{
		{ID: "v6-only", URL: "stun:v6.example:3478", Family: "ipv6", Trust: "local", Enabled: true, FailureDomain: "v6"},
		{ID: "v4-only", URL: "stun:v4.example:3478", Family: "ipv4", Trust: "local", Enabled: true, FailureDomain: "v4"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.native.config.Pool = func() icepolicy.ICEEndpointPool { return pool }
	_, _ = h.native.NewPeerConnection(context.Background(), request(1))
	if got := h.requests[0].ICE.DiscoveryServers(); !slices.Equal(got, []iceconfig.STUNServer{{Host: "v4.example", Port: 3478}}) {
		t.Fatalf("loopback ::1 caused IPv6-only STUN selection: %v", got)
	}
}

func TestLinkLocalIPv6ExcludedFromAddressAndSTUNSelection(t *testing.T) {
	chosen := hostaddress.Select([]networkstate.Address{
		{InterfaceIndex: 1, IP: netip.MustParseAddr("fe80::1%1")},
		{InterfaceIndex: 2, IP: netip.MustParseAddr("fe80::2")},
		{InterfaceIndex: 2, IP: netip.MustParseAddr("169.254.1.2")},
		{InterfaceIndex: 3, IP: netip.MustParseAddr("fd00::1")},
		{InterfaceIndex: 3, IP: netip.MustParseAddr("2001:4860::1")},
		{InterfaceIndex: 4, IP: netip.MustParseAddr("192.168.1.10")},
	}, nil)
	want := []netip.Addr{
		netip.MustParseAddr("169.254.1.2"),
		netip.MustParseAddr("fd00::1"),
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("2001:4860::1"),
	}
	if !slices.Equal(chosen, want) {
		t.Fatalf("selectAddresses = %v, want %v", chosen, want)
	}
	h := newHarness(t)
	h.monitor.state = networkstate.State{Addresses: []networkstate.Address{
		{InterfaceIndex: 19, IP: netip.MustParseAddr("fe80::d94f:e4af:9617:b213%19")},
		{InterfaceIndex: 19, IP: netip.MustParseAddr("192.0.2.1")},
	}}
	pool, err := icepolicy.NewICEEndpointPool([]icepolicy.Endpoint{
		{ID: "v6-only", URL: "stun:v6.example:3478", Family: "ipv6", Trust: "local", Enabled: true, FailureDomain: "v6"},
		{ID: "v4-only", URL: "stun:v4.example:3478", Family: "ipv4", Trust: "local", Enabled: true, FailureDomain: "v4"},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.native.config.Pool = func() icepolicy.ICEEndpointPool { return pool }
	_, _ = h.native.NewPeerConnection(context.Background(), request(1))
	if got := h.requests[0].ICE.DiscoveryServers(); !slices.Equal(got, []iceconfig.STUNServer{{Host: "v4.example", Port: 3478}}) {
		t.Fatalf("link-local fe80:: caused IPv6-only STUN selection: %v", got)
	}
	if got := h.requests[0].SocketLease.Endpoints(); len(got) != 1 || got[0].Addr() != netip.MustParseAddr("192.0.2.1") {
		t.Fatalf("link-local fe80:: allocated socket endpoint: %v", got)
	}
}
func TestProfilesRotateOnceAndNeverLoseSingletonSTUNOnLaterAttempts(t *testing.T) {
	for _, count := range []int{1, 4} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			h := newHarness(t)
			var endpoints []icepolicy.Endpoint
			for i := range count {
				id := fmt.Sprint(i)
				endpoints = append(endpoints, icepolicy.Endpoint{ID: id, URL: "stun:stun" + id + ".example:3478", Family: "any", Trust: "local", Enabled: true, FailureDomain: id})
			}
			pool, err := icepolicy.NewICEEndpointPool(endpoints)
			if err != nil {
				t.Fatal(err)
			}
			h.native.config.Pool = func() icepolicy.ICEEndpointPool { return pool }
			for i := uint64(1); i <= 3; i++ {
				_, _ = h.native.NewPeerConnection(context.Background(), request(i))
			}
			a, b, c := h.requests[0], h.requests[1], h.requests[2]
			primary, backup, retry := a.ICE.DiscoveryServers(), b.ICE.DiscoveryServers(), c.ICE.DiscoveryServers()
			if len(primary) == 0 || len(backup) == 0 || !slices.Equal(backup, retry) || b.ICEProfileID != c.ICEProfileID {
				t.Fatal(primary, backup, retry)
			}
			if count == 1 && !slices.Equal(primary, backup) {
				t.Fatal("singleton was consumed")
			}
			if count == 4 && (len(primary) != 2 || len(backup) != 2 || slices.Contains(primary, backup[0])) {
				t.Fatal("backup did not explore unused domains")
			}
			h.monitor.state.ResumeSequence++
			_, _ = h.native.NewPeerConnection(context.Background(), request(4))
			replacement := h.requests[3]
			if replacement.NetworkGenerationID == c.NetworkGenerationID || replacement.ICEProfileID == c.ICEProfileID || !slices.Equal(replacement.ICE.DiscoveryServers(), retry) {
				t.Fatal("network replacement reset wave footprint", replacement.ICE.DiscoveryServers(), retry)
			}
			_, _ = h.native.NewPeerConnection(context.Background(), request(5))
			if h.requests[4].ICEProfileID != replacement.ICEProfileID {
				t.Fatal("retry changed the rebound profile identity")
			}
			h.native.BeginWave(a.ProtocolSessionID, request(1).Binding.PeerPathID)
			_, _ = h.native.NewPeerConnection(context.Background(), request(6))
			if len(h.requests[5].ICE.DiscoveryServers()) == 0 {
				t.Fatal("new wave could not select")
			}
		})
	}
}
func TestMappedCandidateCannotClaimSTUNSuccess(t *testing.T) {
	h := newHarness(t)
	h.native.config.Pool = icepolicy.DefaultPool
	_, _ = h.native.NewPeerConnection(context.Background(), request(1))
	emit := h.requests[0].Observe
	emit(pionpeer.Event{At: h.now, Candidate: &pionpeer.CandidateFacts{Type: "host", Origin: "ordinary"}})
	emit(pionpeer.Event{At: h.now.Add(time.Second), Candidate: &pionpeer.CandidateFacts{Type: "srflx", Origin: "mapped"}})
	emit(pionpeer.Event{At: h.now.Add(2 * time.Second), Milestone: pionpeer.GatheringComplete})
	facts := h.native.facts.Snapshot()
	if len(facts.Profiles) != 1 || facts.Profiles[0].ServerReflexiveProduced || len(facts.Endpoints) != 0 {
		t.Fatal(facts)
	}
}
func TestObservationQueueFreezesProviderFactsAndReportsExactLossCut(t *testing.T) {
	n := newTestConnectivity(t, Config{ObservationCapacity: 1, Side: SideReceiver})
	defer n.Close(context.Background())
	subject := Subject{ProtocolSessionID: [16]byte{1}, PeerPathID: [16]byte{2}, AttemptID: [16]byte{3}, AttemptSequence: 4, NetworkGenerationID: 5, ICEProfileID: "profile", Side: SideReceiver}
	candidate := &pionpeer.CandidateFacts{Type: "host"}
	pair := &pionpeer.PairFacts{LocalAddress: "192.0.2.1"}
	n.observeProvider(subject, pionpeer.Event{Candidate: candidate, Pair: pair})
	candidate.Type = "mutated"
	pair.LocalAddress = "mutated"
	n.observeReachability(reachability.Event{Endpoint: reachability.Endpoint{Generation: 9}})
	cut := n.CompleteObservations()
	if cut.Enqueued != 1 || cut.CapacityDropped != 1 {
		t.Fatal(cut)
	}
	observation := <-n.Observations()
	if observation.Subject != subject || observation.Provider.Candidate.Type != "host" || observation.Provider.Pair.LocalAddress != "192.0.2.1" {
		t.Fatal(observation)
	}
	if _, ok := <-n.Observations(); ok {
		t.Fatal("source not completed")
	}
	if n.CompleteObservations() != cut {
		t.Fatal("completion changed")
	}
	var absent *NativePeerConnectivity
	if absent.Observations() != nil || absent.CompleteObservations().Enqueued != 0 {
		t.Fatal("absent source")
	}
}
func TestPrewarmIsSessionOwnedUntilSessionClose(t *testing.T) {
	h := newHarness(t)
	session := [16]byte{1}
	if !h.native.ClaimPrewarm(session) || h.native.ClaimPrewarm(session) {
		t.Fatal("prewarm repeated")
	}
	h.native.CloseSession(session)
	if !h.native.ClaimPrewarm([16]byte{2}) {
		t.Fatal("new authenticated session denied")
	}
}

func TestHostOnlyIPv6StaysOffPublicDiscoveryAndMappingPaths(t *testing.T) {
	h := newHarness(t)
	ip := netip.MustParseAddr("2001:db8:1::5")
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: ip})
	pool, err := icepolicy.NewICEEndpointPool([]icepolicy.Endpoint{
		{ID: "v6", Family: "ipv6", URL: "stun:[2001:db8::1]:3478", Trust: "local", Enabled: true},
		{ID: "v4", Family: "ipv4", URL: "stun:192.0.2.1:3478", Trust: "local", Enabled: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	h.native.config.Pool = func() icepolicy.ICEEndpointPool { return pool }
	req := request(1)
	_, _ = h.native.NewPeerConnection(t.Context(), req)
	if len(h.requests) != 1 {
		t.Fatal("no attempt")
	}
	got := h.requests[0]
	lease := got.SocketLease
	if len(lease.Endpoints()) != 2 || lease.HostOnly() != ip || len(lease.TCPEndpoints()) != 2 {
		t.Fatal(lease.Endpoints(), lease.TCPEndpoints())
	}
	if servers := got.ICE.DiscoveryServers(); len(servers) != 1 || servers[0].Host != "192.0.2.1" {
		t.Fatal(servers)
	}
	h.native.mu.Lock()
	key := pathKey{req.ProtocolSessionID, req.Binding.PeerPathID}
	endpoints := h.native.pathEndpointsLocked(h.native.paths[key])
	h.native.mu.Unlock()
	if len(endpoints) != 2 || endpoints[0].Local.Addr() == ip || endpoints[1].Local.Addr() == ip {
		t.Fatalf("gateway demand: %v", endpoints)
	}
}
