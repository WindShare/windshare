package nativepeer

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
)

// UDP prefers the first tunnel and TCP the second. Changing the best UDP
// cost across the best TCP cost reverses ICE order without moving either
// transport's exit, just as a split default can cross a literal /0.
func rankedTunnels(first, second netip.Addr, udpCost uint32) networkstate.State {
	route := func(index int, ip netip.Addr, origin networkstate.RouteOrigin, cost uint32) networkstate.Route {
		return networkstate.Route{
			InterfaceIndex: index, Source: netip.PrefixFrom(ip, ip.BitLen()), Family: 4,
			Gateway: netip.MustParseAddr("192.168.1.1"), Origin: origin, Metric: cost,
		}
	}
	return networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 1, Class: networkstate.ClassVPN, IP: first},
			{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: second},
		},
		Routes: []networkstate.Route{
			route(1, first, networkstate.RoutePolicyUDP, udpCost),
			route(1, first, networkstate.RoutePolicyTCP, 100),
			route(2, second, networkstate.RoutePolicyUDP, 100),
			route(2, second, networkstate.RoutePolicyTCP, 20),
		},
	}
}

func TestPrimaryReorderingKeepsDirectAndRefreshesNewAllocations(t *testing.T) {
	first, second := netip.MustParseAddr("10.1.0.2"), netip.MustParseAddr("10.2.0.2")
	checkPrimaryReorder(t, rankedTunnels(first, second, 10), rankedTunnels(first, second, 30),
		[]netip.Addr{first, second}, []netip.Addr{second, first})
}

func TestBackupDefaultsRefreshQueuedBindsWithoutReplacingLiveSockets(t *testing.T) {
	lan := netip.MustParseAddr("192.168.1.10")
	first, second := netip.MustParseAddr("10.8.0.2"), netip.MustParseAddr("10.9.0.2")
	state := func(cost uint32) networkstate.State {
		return networkstate.State{
			Addresses: []networkstate.Address{
				{InterfaceIndex: 1, IP: lan}, {InterfaceIndex: 2, IP: first}, {InterfaceIndex: 3, IP: second},
			},
			Routes: []networkstate.Route{
				{Family: 4, InterfaceIndex: 1, Metric: 10},
				{Family: 4, InterfaceIndex: 2, Metric: cost},
				{Family: 4, InterfaceIndex: 3, Metric: 30},
			},
		}
	}
	checkPrimaryReorder(t, state(20), state(40), []netip.Addr{lan, first, second}, []netip.Addr{lan, second, first})
}

func checkPrimaryReorder(t *testing.T, before, after networkstate.State, initial, reordered []netip.Addr) {
	t.Helper()
	_, _, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	monitor := n.config.Monitor.(*testMonitor)
	monitor.state = before
	req := request(1)
	active, err := n.PrepareAttempt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := active.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := active.path.lease
	udp, tcp := lease.PrimaryEndpoints()
	if !slices.Equal(lease.PrimaryAddresses(), initial) {
		t.Fatal("wrong initial order", udp)
	}
	pending, err := n.PrepareAttempt(t.Context(), attemptFor(2))
	if err != nil {
		t.Fatal(err)
	}
	defer pending.Close()
	monitor.state = after
	n.Maintain(t.Context())
	if active.ctx.Err() != nil || n.NetworkGeneration() != lease.GenerationID() || active.path.lease != lease {
		t.Fatal("ranking change retired an admitted direct path")
	}
	select {
	case change := <-changes:
		t.Fatalf("spurious network change: %+v", change)
	default:
	}
	fresh, err := pending.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if got := pending.path.lease.PrimaryAddresses(); !slices.Equal(got, reordered) {
		t.Fatal("queued allocation missed new order", got)
	}
	if err := pc.Close(); err != nil {
		t.Fatal(err)
	}
	retry, err := n.NewPeerConnection(t.Context(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	defer retry.Close()
	warm := active.path.lease
	gotUDP, gotTCP := warm.PrimaryEndpoints()
	if !warm.SameAllocation(lease) || !slices.Equal(udp, gotUDP) || !slices.Equal(tcp, gotTCP) {
		t.Fatal("serialized retry replaced or reordered existing ports", gotUDP, gotTCP)
	}
	// An overlapping retry must use isolated sockets even on the same path.
	replacement, err := n.NewPeerConnection(t.Context(), request(3))
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if got := active.path.lease; got.SameAllocation(warm) || !slices.Equal(got.PrimaryAddresses(), reordered) {
		t.Fatal("isolated replacement missed new order", got.PrimaryAddresses())
	}
	monitor.state.Addresses[0].Deprecated = true
	n.Maintain(t.Context())
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || pending.ctx.Err() == nil || n.NetworkGeneration() == lease.GenerationID() {
			t.Fatal("lost binding did not retire the generation", change)
		}
	default:
		t.Fatal("lost binding did not trigger recovery")
	}
}

func TestPrimaryReorderingPinsSharedIPMappingToAllocation(t *testing.T) {
	h := newHarness(t)
	n := h.native
	defer n.Close(t.Context())
	ip := netip.MustParseAddr("192.168.1.5")
	h.monitor.state = rankedTunnels(ip, ip, 10)
	snapshot, _, err := h.monitor.Poll(t.Context(), h.now)
	if err != nil {
		t.Fatal(err)
	}
	var gateways []reachability.Gateway
	for _, client := range gateway.Defaults(snapshot, nil) {
		gateways = append(gateways, &selectedGateway{Selector: client.(reachability.Selector)})
	}
	n.config.Reachability = reachability.New(reachability.Config{Now: n.config.Now, Gateways: gateways})
	req := request(1)
	if _, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
		t.Fatal(err)
	}
	h.startProvider(t, req)
	n.Maintain(t.Context())
	h.now = h.now.Add(reachability.DefaultHeadStart)
	n.Maintain(t.Context())
	h.requests[0].Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "udp"}})
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	local := h.requests[0].SocketLease.Endpoints()[0]
	h.monitor.state = rankedTunnels(ip, ip, 30)
	n.Maintain(t.Context())
	h.startProvider(t, attemptFor(2))
	endpoints := func(r AttemptRequest) []reachability.Endpoint {
		n.mu.Lock()
		defer n.mu.Unlock()
		return n.pathEndpointsLocked(n.paths[pathKey{r.ProtocolSessionID, r.Binding.PeerPathID}])
	}
	for _, tc := range []struct {
		req  AttemptRequest
		want string
	}{{req, "1"}, {attemptFor(2), "2"}} {
		got := endpoints(tc.req)
		if len(got) != 2 || got[0].Egress != tc.want || got[1].Egress != tc.want {
			t.Fatalf("want one UDP and TCP owner on interface %s, got %v", tc.want, got)
		}
	}
	if !slices.ContainsFunc(n.config.Reachability.Facts(), func(f reachability.Fact) bool {
		return f.GatewayID != "" && f.Endpoint.Egress == "1" && f.Endpoint.Protocol == reachability.UDP && f.Endpoint.Local == local
	}) {
		t.Fatal("reordering revoked the selected gateway mapping")
	}
}
