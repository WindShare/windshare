package nativepeer

import (
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
)

// Keep the real gateway selectors, but never send control traffic to a router.
type selectedGateway struct {
	mappedGateway
	reachability.Selector
}

func TestSharedIPMappingOwnership(t *testing.T) {
	v6 := netip.MustParseAddr("2001:db8::5")
	v4 := netip.MustParseAddr("192.168.1.5")
	router := netip.MustParseAddr("192.168.1.1")
	source := netip.PrefixFrom(v4, v4.BitLen())
	for _, tc := range []struct {
		name     string
		ip       netip.Addr
		routes   []networkstate.Route
		udp, tcp string
	}{
		{"host-only IPv6 sorts before primary in snapshot", v6, []networkstate.Route{
			{InterfaceIndex: 2, Family: 6, Gateway: netip.MustParseAddr("2001:db8::1")},
		}, "2", "2"},
		{"two eligible primaries respect candidate order", v4, []networkstate.Route{
			{InterfaceIndex: 1, Family: 4, Gateway: router, Metric: 10},
			{InterfaceIndex: 2, Family: 4, Gateway: router, Metric: 5},
		}, "2", "2"},
		{"preferred primary has no router", v4, []networkstate.Route{
			{InterfaceIndex: 1, Family: 4, Gateway: router, Metric: 10},
			{InterfaceIndex: 2, Family: 4, Metric: 5},
		}, "1", "1"},
		{"transport grants differ", v4, []networkstate.Route{
			{InterfaceIndex: 1, Family: 4, Gateway: router, Source: source, Origin: networkstate.RoutePolicyTCP},
			{InterfaceIndex: 2, Family: 4, Gateway: router, Source: source, Origin: networkstate.RoutePolicyUDP},
		}, "2", "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			defer h.native.Close(t.Context())
			h.monitor.state = networkstate.State{
				Addresses: []networkstate.Address{{InterfaceIndex: 1, IP: tc.ip}, {InterfaceIndex: 2, IP: tc.ip}},
				Routes:    tc.routes,
			}
			snapshot, _, err := h.monitor.Poll(t.Context(), h.now)
			if err != nil {
				t.Fatal(err)
			}
			var gateways []reachability.Gateway
			for _, client := range gateway.Defaults(snapshot, nil) {
				gateways = append(gateways, &selectedGateway{Selector: client.(reachability.Selector)})
			}
			authority := reachability.New(reachability.Config{Now: func() time.Time { return h.now }, Gateways: gateways})
			h.native.config.Reachability = authority
			req := request(1)
			if _, err := h.native.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true); err != nil {
				t.Fatal(err)
			}
			_, _ = h.native.NewPeerConnection(t.Context(), req)
			if len(h.requests) != 1 {
				t.Fatal("missing first attempt")
			}
			lease := h.requests[0].SocketLease
			if len(lease.Endpoints()) != 1 || len(lease.TCPEndpoints()) != 1 || lease.HostOnly().IsValid() {
				t.Fatal("shared IP must bind once per transport as primary", lease.Endpoints(), lease.TCPEndpoints())
			}
			h.native.Maintain(t.Context())
			h.now = h.now.Add(reachability.DefaultHeadStart)
			h.native.Maintain(t.Context())
			_, _ = h.native.NewPeerConnection(t.Context(), request(2))
			if len(h.requests) != 2 || !lease.SameAllocation(h.requests[1].SocketLease) {
				t.Fatal("retry replaced shared sockets")
			}
			want := map[reachability.Protocol]string{reachability.UDP: tc.udp, reachability.TCP: tc.tcp}
			for _, fact := range authority.Facts() {
				if fact.GatewayID == "" {
					continue
				}
				endpoint := fact.Endpoint
				if endpoint.Egress != want[endpoint.Protocol] || endpoint.Local.Addr() != tc.ip {
					t.Fatalf("mapping %+v, expected egress %v", endpoint, want)
				}
				delete(want, endpoint.Protocol)
			}
			if len(want) > 0 {
				t.Fatalf("missing mappings %v", want)
			}
		})
	}
}

func TestSharedIPOwnersFollowLeaseGenerationAndLateTCP(t *testing.T) {
	h := newHarness(t)
	ip := netip.MustParseAddr("192.168.1.5")
	h.monitor.state = networkstate.State{
		Addresses: []networkstate.Address{{InterfaceIndex: 1, IP: ip}, {InterfaceIndex: 2, IP: ip}},
		Routes:    []networkstate.Route{{InterfaceIndex: 2, Family: 4}},
	}
	if err := h.native.refreshNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	lease, err := h.native.config.Sockets.AcquirePlan([16]byte{1}, h.native.NetworkGeneration(), [16]byte{2}, h.native.addresses.sockets)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	path := &pathResources{pathAllocation: h.native.addresses.allocation(lease), generation: lease.GenerationID()}
	endpoints := func() []reachability.Endpoint {
		h.native.mu.Lock()
		defer h.native.mu.Unlock()
		return h.native.pathEndpointsLocked(path)
	}
	// A gatewayless primary still owns the host facts. TCP can become available
	// after the first demand if the provider retries the optional bind.
	if got := endpoints(); len(got) != 1 || got[0].Egress != "2" || got[0].Protocol != reachability.UDP {
		t.Fatal(got)
	}
	if err := lease.PrepareTCP(); err != nil {
		t.Fatal(err)
	}
	if got := endpoints(); len(got) != 2 || got[1].Egress != "2" || got[1].Protocol != reachability.TCP {
		t.Fatal(got)
	}
	h.monitor.state.Routes[0].InterfaceIndex = 1
	if err := h.native.refreshNetwork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := endpoints(); len(got) != 0 {
		t.Fatal("old lease acquired the new generation's egress", got)
	}
}
