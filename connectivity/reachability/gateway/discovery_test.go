package gateway

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
)

func TestPCPDiscoveryGroupsAndPrecedence(t *testing.T) {
	input := PCPDiscovery{Egress: "7", DHCPv4: []byte{8, 192, 168, 1, 1, 192, 168, 1, 2, 4, 10, 0, 0, 1}}
	servers, err := DiscoverPCP(input)
	if err != nil || len(servers) != 2 || len(servers[0].Addresses) != 2 {
		t.Fatal(servers, err)
	}
	v6 := netip.MustParseAddr("2001:4860::1").As16()
	mapped := netip.MustParseAddr("192.168.1.1").As16()
	input.DHCPv4 = nil
	input.DHCPv6 = [][]byte{v6[:], mapped[:]}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 2 || !servers[1].Addresses[0].Is4() {
		t.Fatal(servers, err)
	}
	input.Configured = []PCPServer{{Egress: "7", Addresses: []netip.Addr{netip.MustParseAddr("192.168.1.3")}}}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 || servers[0].Addresses[0].String() != "192.168.1.3" {
		t.Fatal(servers, err)
	}
	input.Configured[0].Addresses[0] = netip.MustParseAddr("192.168.1.4")
	if servers[0].Addresses[0].String() != "192.168.1.3" {
		t.Fatal("mutable config")
	}
	catalog, err := (DHCPOptions{V4: []byte{4, 224, 0, 0, 1}}).catalog("7")
	fallback := catalog.forRoute(netip.MustParseAddr("192.168.1.1"))
	if err != nil || fallback.Source != r.DefaultRouterFallback || len(fallback.Groups) != 1 {
		t.Fatal("discard multicast then fallback", err)
	}
	if len(catalog.forRoute(netip.MustParseAddr("127.0.0.1")).Groups) != 0 {
		t.Fatal("accepted loopback router")
	}
	for _, bad := range []PCPDiscovery{
		{DHCPv4: []byte{0}}, {DHCPv4: []byte{3, 1, 2, 3}}, {DHCPv4: []byte{8, 1, 2, 3, 4}}, {DHCPv6: [][]byte{{1}}},
		{Egress: "7", Configured: []PCPServer{{Egress: "8", Addresses: []netip.Addr{netip.MustParseAddr("10.0.0.1")}}}},
		{Configured: []PCPServer{{Addresses: []netip.Addr{netip.MustParseAddr("127.0.0.1")}}}},
	} {
		if _, err := DiscoverPCP(bad); err == nil {
			t.Fatal(bad)
		}
	}
}

func TestMixedDHCPGroupsKeepTheirBoundaries(t *testing.T) {
	first := netip.MustParseAddr("192.168.1.9")
	second := netip.MustParseAddr("192.168.1.10")
	third := netip.MustParseAddr("192.168.1.11")
	native := netip.MustParseAddr("2001:4860::1")
	option := func(addrs ...netip.Addr) []byte {
		var data []byte
		for _, addr := range addrs {
			ip := addr.As16()
			data = append(data, ip[:]...)
		}
		return data
	}
	options := DHCPOptions{V6: [][]byte{option(first, native, second), option(third)}}
	catalog, err := options.catalog("7")
	if err != nil {
		t.Fatal(err)
	}
	clear(options.V6[0])
	v4 := catalog.forRoute(netip.MustParseAddr("192.168.1.1"))
	v6 := catalog.forRoute(netip.MustParseAddr("fe80::1%7"))
	if v4.Source != r.ProvisionedRouters || len(v4.Groups) != 2 || !slices.Equal(v4.Groups[0], []netip.Addr{first, second}) || !slices.Equal(v4.Groups[1], []netip.Addr{third}) {
		t.Fatalf("IPv4 groups = %v", v4)
	}
	if v6.Source != r.ProvisionedRouters || len(v6.Groups) != 1 || !slices.Equal(v6.Groups[0], []netip.Addr{native}) {
		t.Fatalf("IPv6 groups = %v", v6)
	}
}

func TestSourceRoutesShareDiscoveryOnlyOnTheirOwnEgress(t *testing.T) {
	router := netip.MustParseAddr("192.168.1.1")
	state := networkstate.State{}
	for _, c := range []struct {
		index  int
		source string
	}{
		{2, "192.168.1.2"}, {2, "192.168.1.3"}, {3, "192.168.1.4"},
	} {
		ip := netip.MustParseAddr(c.source)
		state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: c.index, IP: ip})
		state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: c.index, Family: 4, Gateway: router, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(ip, ip.BitLen())})
	}
	snapshot, _ := (&networkstate.Observer{}).Observe(state, time.Now())
	gateways := Defaults(snapshot, nil)
	var egresses []string
	for _, client := range gateways {
		if p, ok := client.(*PCP); ok {
			egresses = append(egresses, p.Egress)
			for _, addr := range state.Addresses {
				if p.Sources.Allows(addr.IP) != (p.Egress == EgressID(addr.InterfaceIndex)) {
					t.Fatalf("router on %v has sources %v", p.Egress, p.Sources)
				}
			}
		}
	}
	if len(gateways) != 6 || !slices.Equal(egresses, []string{"2", "3"}) {
		t.Fatalf("gateway count %d, PCP egresses %v", len(gateways), egresses)
	}
}

func TestGatewayDefaultsOrderAndObserverWiring(t *testing.T) {
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7}},
		Routes:    []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")}, {InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")}, {InterfaceIndex: 8, Family: 4}},
	}, time.Now())
	called := false
	defaults := Defaults(snapshot, func(r.Event) { called = true })
	if len(defaults) != 4 || EgressID(7) != "7" {
		t.Fatal(defaults)
	}
	pcpV4, ok := defaults[0].(*PCP)
	if !ok || pcpV4.Observe == nil {
		t.Fatalf("defaults[0] = %#v, want *PCP with Observe", defaults[0])
	}
	if _, ok := defaults[1].(*NATPMP); !ok {
		t.Fatalf("defaults[1] = %T, want *NATPMP", defaults[1])
	}
	auto, ok := defaults[2].(*upnp.Auto)
	if !ok || auto.Gateway != netip.MustParseAddr("192.168.1.1") || auto.Egress != "7" || auto.DiscoveryLocal != netip.MustParseAddr("192.168.1.2") || auto.Observe == nil {
		t.Fatalf("defaults[2] = %#v", defaults[2])
	}
	auto.Observe(r.Event{})
	if !called {
		t.Fatal("observe callback not forwarded to upnp.Auto")
	}
	if _, ok := defaults[3].(*PCP); !ok {
		t.Fatalf("defaults[3] = %T, want IPv6 *PCP", defaults[3])
	}
}

func TestDefaultsSelectScopedDiscoveryPerEgress(t *testing.T) {
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{
			{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("2001:4860::a"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("fe80::a%7"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("fe80::b%12"), InterfaceIndex: 12},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")},
			{InterfaceIndex: 12, Family: 6, Gateway: netip.MustParseAddr("fe80::1%12")},
			{InterfaceIndex: 12, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("2001:4860::b")},
		},
	}, time.Now())
	discovery := NewDiscovery(nil)
	defer discovery.Close()
	var sources []string
	for _, gw := range discovery.Gateways(snapshot, nil) {
		if auto, ok := gw.(*upnp.Auto); ok {
			sources = append(sources, auto.DiscoveryLocal.String())
		}
	}
	if !slices.Equal(sources, []string{"192.168.1.2", "fe80::a%7", "fe80::b%12"}) {
		t.Fatal(sources)
	}
}

func TestCrossFamilyNextHopDoesNotAuthorizeMapping(t *testing.T) {
	v4 := netip.MustParseAddr("192.168.1.2")
	v6 := netip.MustParseAddr("2001:db8::2")
	router := netip.MustParseAddr("fe80::1%7")
	state := networkstate.State{
		Addresses: []networkstate.Address{{InterfaceIndex: 7, IP: v4}, {InterfaceIndex: 7, IP: v6}},
		Routes:    []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: router, Source: netip.PrefixFrom(v4, 32)}},
	}
	var observer networkstate.Observer
	first, _ := observer.Observe(state, time.Now())
	if len(first.Routes()) != 1 || len(Defaults(first, nil)) != 0 {
		t.Fatalf("IPv4 forwarding via IPv6 cannot grant mappings: %+v", first.Routes())
	}
	state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 7, Family: 6, Gateway: router})
	second, _ := observer.Observe(state, time.Now())
	gateways := Defaults(second, nil)
	if len(gateways) != 1 {
		t.Fatalf("missing independent IPv6 router: %v", gateways)
	}
	pcp, ok := gateways[0].(*PCP)
	if !ok || !pcp.Sources.Allows(v6) {
		t.Fatalf("IPv4 selector leaked into IPv6 mapping: %+v", gateways[0])
	}
}

func TestDefaultsPreservesRouteMetricOrderAndStrictFamilyApplicability(t *testing.T) {
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{
			{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("fe80::a%7"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("2001:4860::a"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("10.0.0.2"), InterfaceIndex: 9},
			{IP: netip.MustParseAddr("2001:4860::b"), InterfaceIndex: 9},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Metric: 10},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7"), Metric: 10},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::2%7"), Metric: 20},
			{InterfaceIndex: 9, Family: 4, Gateway: netip.MustParseAddr("10.0.0.1"), Metric: 10},
			{InterfaceIndex: 9, Family: 6, Gateway: netip.MustParseAddr("2001:4860::1"), Metric: 10},
		},
	}, time.Now())
	defaults := Defaults(snapshot, nil)
	v4Req7 := r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("192.168.1.2:4000"), Protocol: r.UDP}}
	v6Req7 := r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("[2001:4860::a]:4000"), Protocol: r.UDP}}
	v6Req9 := r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "9", Local: netip.MustParseAddrPort("[2001:4860::b]:4000"), Protocol: r.UDP}}
	var v4Order7, v6Order7 []string
	for _, gw := range defaults {
		switch g := gw.(type) {
		case *PCP:
			if g.Applicable(v4Req7) {
				v4Order7 = append(v4Order7, "pcp:"+g.Server.Addr().String())
			}
			if g.Applicable(v6Req7) {
				v6Order7 = append(v6Order7, "pcp:"+g.Server.Addr().String())
			}
		case *NATPMP:
			if g.Applicable(v4Req7) {
				v4Order7 = append(v4Order7, "natpmp:"+g.Server.Addr().String())
			}
			if g.Applicable(v6Req7) {
				t.Fatalf("NAT-PMP unexpectedly accepted IPv6 request: %+v", g)
			}
		case *upnp.Auto:
			if g.Egress == "7" {
				if g.Gateway.Is4() {
					if !g.Applicable(v4Req7) || g.Applicable(v6Req7) {
						t.Fatalf("IPv4 UPnP applicability mismatch: v4=%v v6=%v", g.Applicable(v4Req7), g.Applicable(v6Req7))
					}
					v4Order7 = append(v4Order7, "upnp:"+g.Gateway.String())
				} else {
					if g.Applicable(v4Req7) || !g.Applicable(v6Req7) {
						t.Fatalf("IPv6 UPnP applicability mismatch: v4=%v v6=%v", g.Applicable(v4Req7), g.Applicable(v6Req7))
					}
					v6Order7 = append(v6Order7, "upnp:"+g.Gateway.String())
				}
			}
			if g.Egress == "9" && g.Gateway.Is4() && g.Applicable(v6Req9) {
				t.Fatalf("IPv4 UPnP on egress 9 unexpectedly accepted IPv6 request")
			}
		}
	}
	wantV4Order7 := []string{"pcp:192.168.1.1", "natpmp:192.168.1.1", "upnp:192.168.1.1"}
	if !slices.Equal(v4Order7, wantV4Order7) {
		t.Fatalf("egress 7 IPv4 order = %v, want %v", v4Order7, wantV4Order7)
	}
	wantV6Order7 := []string{"pcp:fe80::1%7", "upnp:fe80::1%7", "pcp:fe80::2%7", "upnp:fe80::2%7"}
	if !slices.Equal(v6Order7, wantV6Order7) {
		t.Fatalf("egress 7 IPv6 order = %v, want %v", v6Order7, wantV6Order7)
	}
}

func TestDiscoveryGatewaysPreserveSelectorScoping(t *testing.T) {
	now := time.Unix(1000, 0)
	observer := networkstate.Observer{}
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{
			{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("2001:4860::a"), InterfaceIndex: 7},
			{IP: netip.MustParseAddr("10.0.0.2"), InterfaceIndex: 9},
			{IP: netip.MustParseAddr("2001:4860::b"), InterfaceIndex: 9},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")},
			{InterfaceIndex: 9, Family: 4, Gateway: netip.MustParseAddr("10.0.0.1")},
			{InterfaceIndex: 9, Family: 6, Gateway: netip.MustParseAddr("fe80::1%9")},
		},
	}, now)
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		return DHCPOptions{}, r.ErrUnavailable
	}})
	defer discovery.Close()

	var pcpGateways []r.Gateway
	var probed []netip.Addr
	for _, gw := range discovery.Gateways(snapshot, nil) {
		if _, ok := gw.(r.Selector); !ok {
			t.Fatalf("gateway %T does not implement reachability.Selector", gw)
		}
		if p, ok := gw.(*discoveredPCP); ok {
			p.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, _ []byte) ([]byte, error) {
				probed = append(probed, server.Addr())
				return nil, r.ErrUnavailable
			}
			pcpGateways = append(pcpGateways, p)
		}
	}
	if len(pcpGateways) != 4 {
		t.Fatalf("discoveredPCP count = %d, want 4", len(pcpGateways))
	}

	var unavailable int
	a := r.New(r.Config{
		Now:      func() time.Time { return now },
		Gateways: pcpGateways,
		Observe: func(e r.Event) {
			if e.Kind == "gateway-unavailable" {
				unavailable++
			}
		},
	})
	defer a.Close(t.Context())
	req := r.Request{Endpoint: r.Endpoint{Generation: snapshot.GenerationID(), Egress: "7", Local: netip.MustParseAddrPort("[2001:4860::a]:4000"), Protocol: r.UDP}}
	if err := a.SetDemand(r.Demand{ID: "v6-7", Endpoint: req.Endpoint, Content: true, Until: now.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	a.Reconcile(t.Context(), nil)
	now = now.Add(r.DefaultHeadStart)
	if a.Reconcile(t.Context(), nil).FallbackPending {
		t.Fatal("inapplicable discoveredPCP gateways remained in plan")
	}
	want := []netip.Addr{netip.MustParseAddr("fe80::1%7")}
	if !slices.Equal(probed, want) || unavailable != 1 {
		t.Fatalf("probed = %v, unavailable = %d, want %v / 1", probed, unavailable, want)
	}
}

func TestSourcePolicyScopesAllGatewayProtocols(t *testing.T) {
	lan := netip.MustParseAddr("10.0.0.5")
	bound := netip.MustParseAddr("10.10.1.5")
	main := netip.MustParseAddr("10.0.0.1")
	router := netip.MustParseAddr("10.10.1.1")
	state := networkstate.State{
		Addresses: []networkstate.Address{{InterfaceIndex: 7, IP: lan}, {InterfaceIndex: 7, IP: bound}},
		Routes: []networkstate.Route{
			{InterfaceIndex: 7, Family: 4, Gateway: main},
			{InterfaceIndex: 7, Family: 4, Gateway: router, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(bound, bound.BitLen())},
		},
	}
	snapshot, _ := (&networkstate.Observer{}).Observe(state, time.Now())
	discovery := NewDiscovery(nil)
	defer discovery.Close()
	clients := discovery.Gateways(snapshot, nil)
	if len(clients) != 6 {
		t.Fatalf("gateways: %v", clients)
	}
	for _, tc := range []struct {
		offset                int
		server, source, wrong netip.Addr
	}{{0, main, lan, bound}, {3, router, bound, lan}} {
		pcp := clients[tc.offset].(*discoveredPCP)
		pmp := clients[tc.offset+1].(*NATPMP)
		auto := clients[tc.offset+2].(*upnp.Auto)
		if pcp.fallback.Server.Addr() != tc.server || pcp.address.IP != tc.source ||
			pmp.Server.Addr() != tc.server || auto.Gateway != tc.server || auto.DiscoveryLocal != tc.source {
			t.Fatalf("gateway %v selected DHCP %v, UPnP %v", tc.server, pcp.address.IP, auto.DiscoveryLocal)
		}
		for _, client := range []r.Selector{pcp.fallback, pcp, pmp, auto} {
			req := request()
			req.Endpoint.Local = netip.AddrPortFrom(tc.source, 4000)
			if !client.Applicable(req) {
				t.Errorf("%T rejected valid source %v for %v", client, tc.source, tc.server)
			}
			req.Endpoint.Local = netip.AddrPortFrom(tc.wrong, 4000)
			if client.Applicable(req) {
				t.Errorf("%T accepted unrelated source %v for %v", client, tc.wrong, tc.server)
			}
		}
	}
}

func TestIPv6PolicyScopesEndpointWithoutChangingDiscoveryZone(t *testing.T) {
	local := netip.MustParseAddr("fe80::10%7")
	bound := netip.MustParseAddr("2606:4700::10")
	state := networkstate.State{
		Addresses: []networkstate.Address{{InterfaceIndex: 7, IP: local}, {InterfaceIndex: 7, IP: bound}},
		Routes: []networkstate.Route{{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7"),
			Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(bound, bound.BitLen())}},
	}
	snap, _ := (&networkstate.Observer{}).Observe(state, time.Now())
	clients := Defaults(snap, nil)
	if len(clients) != 2 || clients[1].(*upnp.Auto).DiscoveryLocal != local {
		t.Fatalf("scoped IPv6 discovery: %v", clients)
	}
	for _, client := range clients {
		req := request()
		req.Endpoint.Local = netip.AddrPortFrom(bound, 4000)
		if !client.(r.Selector).Applicable(req) {
			t.Fatalf("%T rejected bound IPv6", client)
		}
		req.Endpoint.Local = netip.AddrPortFrom(bound.Next(), 4000)
		if client.(r.Selector).Applicable(req) {
			t.Fatalf("%T accepted unrelated IPv6", client)
		}
	}
}

func TestGatewayGrantsFollowEndpointTransport(t *testing.T) {
	local := netip.MustParseAddr("192.168.1.2")
	main := netip.MustParseAddr("192.168.1.1")
	udp := netip.MustParseAddr("192.168.1.3")
	tcp := netip.MustParseAddr("192.168.1.4")
	for _, tc := range []struct {
		name     string
		udp, tcp netip.Addr
	}{
		{"UDP override", udp, main}, {"TCP override", main, tcp}, {"separate policies", udp, tcp}, {"same router", udp, udp},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := networkstate.State{Addresses: []networkstate.Address{{IP: local, InterfaceIndex: 7}},
				Routes: []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: main}}}
			for origin, gw := range map[networkstate.RouteOrigin]netip.Addr{networkstate.RoutePolicyUDP: tc.udp, networkstate.RoutePolicyTCP: tc.tcp} {
				if gw != main {
					state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 7, Family: 4, Gateway: gw, Origin: origin, Source: netip.PrefixFrom(local, local.BitLen())})
				}
			}
			snap, _ := (&networkstate.Observer{}).Observe(state, time.Now())
			clients := Defaults(snap, nil)
			routers := 2
			if tc.udp == tc.tcp {
				routers = 1
			}
			if len(clients) != 3*routers {
				t.Fatalf("gateways=%v", clients)
			}
			for proto, gw := range map[r.Protocol]netip.Addr{r.UDP: tc.udp, r.TCP: tc.tcp} {
				req := request()
				req.Endpoint.Protocol = proto
				var accepted []netip.Addr
				for _, client := range clients {
					if client.(r.Selector).Applicable(req) {
						accepted = append(accepted, client.(interface{ CreationRouter() netip.Addr }).CreationRouter())
					}
				}
				if !slices.Equal(accepted, []netip.Addr{gw, gw, gw}) {
					t.Fatalf("protocol %v accepted %v, want only %v", proto, accepted, gw)
				}
			}
		})
	}
}

func TestPCPDiscoveryUnmapsAndValidatesIPv4MappedAddresses(t *testing.T) {
	mappedRouter := netip.MustParseAddr("::ffff:192.168.1.3")
	parsedSlice, ok := netip.AddrFromSlice(net.ParseIP("192.168.1.4"))
	if !ok || !parsedSlice.Is4In6() {
		t.Fatalf("expected IPv4-mapped slice address, got %v (ok=%v)", parsedSlice, ok)
	}
	linkLocal := netip.MustParseAddr("fe80::1%7")

	configured := []PCPServer{{Egress: "7", Addresses: []netip.Addr{mappedRouter, parsedSlice, linkLocal}}}
	servers, err := DiscoverPCP(PCPDiscovery{Egress: "7", Configured: configured})
	if err != nil {
		t.Fatalf("DiscoverPCP valid mapped configured server failed: %v", err)
	}
	wantAddrs := []netip.Addr{netip.MustParseAddr("192.168.1.3"), netip.MustParseAddr("192.168.1.4"), linkLocal}
	if len(servers) != 1 || !slices.Equal(servers[0].Addresses, wantAddrs) {
		t.Errorf("DiscoverPCP(Configured) = %v, want %v", servers, wantAddrs)
	}
	if !configured[0].Addresses[0].Is4In6() {
		t.Errorf("DiscoverPCP mutated caller slice: %v", configured[0].Addresses[0])
	}

	for _, tc := range []struct {
		name string
		addr netip.Addr
	}{
		{"mapped loopback", netip.MustParseAddr("::ffff:127.0.0.1")},
		{"mapped unspecified", netip.MustParseAddr("::ffff:0.0.0.0")},
		{"mapped multicast", netip.MustParseAddr("::ffff:224.0.0.1")},
		{"zoned mapped ipv4", netip.MustParseAddr("::ffff:192.168.1.3%7")},
		{"zoned mapped loopback", netip.MustParseAddr("::ffff:127.0.0.1%7")},
	} {
		_, err := DiscoverPCP(PCPDiscovery{
			Egress:     "7",
			Configured: []PCPServer{{Egress: "7", Addresses: []netip.Addr{tc.addr}}},
		})
		if !errors.Is(err, r.ErrInvalid) {
			t.Errorf("DiscoverPCP(%s = %v) err = %v, want %v", tc.name, tc.addr, err, r.ErrInvalid)
		}
	}

	var catalog pcpCatalog
	nativeV6 := netip.MustParseAddr("2001:4860::1")
	catalog.add(PCPServer{Egress: "7", Addresses: []netip.Addr{mappedRouter, nativeV6}})

	v4Offer := catalog.forRoute(netip.MustParseAddr("::ffff:192.168.1.1"))
	if v4Offer.Source != r.ProvisionedRouters || len(v4Offer.Groups) != 1 || !slices.Equal(v4Offer.Groups[0], []netip.Addr{netip.MustParseAddr("192.168.1.3")}) {
		t.Errorf("catalog.forRoute(::ffff:192.168.1.1) = %+v, want provisioned IPv4 [192.168.1.3]", v4Offer)
	}
	v6Offer := catalog.forRoute(linkLocal)
	if v6Offer.Source != r.ProvisionedRouters || len(v6Offer.Groups) != 1 || !slices.Equal(v6Offer.Groups[0], []netip.Addr{nativeV6}) {
		t.Errorf("catalog.forRoute(fe80::1%%7) = %+v, want provisioned IPv6 [%v]", v6Offer, nativeV6)
	}
	if groups := catalog.forFamily(netip.MustParseAddr("::ffff:192.168.1.1%7")); len(groups) != 0 {
		t.Errorf("catalog.forFamily(zoned mapped) = %v, want nil", groups)
	}
	if groups := catalog.forFamily(netip.Addr{}); len(groups) != 0 {
		t.Errorf("catalog.forFamily(invalid) = %v, want nil", groups)
	}

	var empty pcpCatalog
	fallback := empty.forRoute(netip.MustParseAddr("::ffff:192.168.1.1"))
	if fallback.Source != r.DefaultRouterFallback || len(fallback.Groups) != 1 || !slices.Equal(fallback.Groups[0], []netip.Addr{netip.MustParseAddr("192.168.1.1")}) {
		t.Errorf("empty.forRoute(::ffff:192.168.1.1) = %+v, want fallback [192.168.1.1]", fallback)
	}
	for _, bad := range []netip.Addr{
		netip.MustParseAddr("::ffff:127.0.0.1"),
		netip.MustParseAddr("::ffff:0.0.0.0"),
		netip.MustParseAddr("::ffff:224.0.0.1"),
		netip.MustParseAddr("::ffff:192.168.1.1%7"),
	} {
		if offer := empty.forRoute(bad); len(offer.Groups) != 0 {
			t.Errorf("empty.forRoute(%v) = %+v, want empty offer", bad, offer)
		}
	}
}
