package gateway

import (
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
	if err != nil || len(catalog.forRoute(netip.MustParseAddr("192.168.1.1"), "7")) != 1 {
		t.Fatal("discard multicast then fallback", err)
	}
	if len(catalog.forRoute(netip.MustParseAddr("127.0.0.1"), "7")) != 0 {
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
	v4 := catalog.forRoute(netip.MustParseAddr("192.168.1.1"), "7")
	v6 := catalog.forRoute(netip.MustParseAddr("fe80::1%7"), "7")
	if len(v4) != 2 || !slices.Equal(v4[0].Addresses, []netip.Addr{first, second}) || !slices.Equal(v4[1].Addresses, []netip.Addr{third}) {
		t.Fatalf("IPv4 groups = %v", v4)
	}
	if len(v6) != 1 || !slices.Equal(v6[0].Addresses, []netip.Addr{native}) {
		t.Fatalf("IPv6 groups = %v", v6)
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
	if _, ok := defaults[0].(*PCP); !ok {
		t.Fatalf("defaults[0] = %T, want *PCP", defaults[0])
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
