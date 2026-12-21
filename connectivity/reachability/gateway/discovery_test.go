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
	input = PCPDiscovery{Egress: "7", DefaultRouters: []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("127.0.0.1")}}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 {
		t.Fatal(servers, err)
	}
	input.DHCPv4 = []byte{4, 224, 0, 0, 1}
	servers, err = DiscoverPCP(input)
	if err != nil || len(servers) != 1 {
		t.Fatal("discard multicast then fallback")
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

func TestDefaultsSharesFirewallGateAndPreservesIPv6RouteMetricOrder(t *testing.T) {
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
	v6Req7 := r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "7", Local: netip.MustParseAddrPort("[2001:4860::a]:4000"), Protocol: r.UDP}}
	v6Req9 := r.Request{Endpoint: r.Endpoint{Generation: 1, Egress: "9", Local: netip.MustParseAddrPort("[2001:4860::b]:4000"), Protocol: r.UDP}}
	var preferred7 []string
	var compat7, compat9 r.Preference
	var v4Gate7, primaryV6Gate7, secondaryV6Gate7 *upnp.FirewallGate
	for _, gw := range defaults {
		switch g := gw.(type) {
		case *PCP:
			if g.Preference(v6Req7) == r.Preferred {
				preferred7 = append(preferred7, "pcp:"+g.Server.Addr().String())
			}
		case *upnp.Auto:
			if g.Egress == "7" {
				pref := g.Preference(v6Req7)
				if g.Gateway.Is4() {
					compat7 = pref
					v4Gate7 = g.FirewallGate
				} else {
					if pref != r.Preferred {
						t.Fatalf("native IPv6 UPnP preference = %v, want Preferred", pref)
					}
					preferred7 = append(preferred7, "upnp:"+g.Gateway.String())
					if g.Gateway == netip.MustParseAddr("fe80::1%7") {
						primaryV6Gate7 = g.FirewallGate
					} else {
						secondaryV6Gate7 = g.FirewallGate
					}
				}
			}
			if g.Egress == "9" && g.Gateway.Is4() {
				compat9 = g.Preference(v6Req9)
			}
		}
	}
	wantPreferred7 := []string{"pcp:fe80::1%7", "upnp:fe80::1%7", "pcp:fe80::2%7", "upnp:fe80::2%7"}
	if !slices.Equal(preferred7, wantPreferred7) {
		t.Fatalf("egress 7 IPv6 preferred order = %v, want %v", preferred7, wantPreferred7)
	}
	if compat7 != r.Compatibility || compat9 != r.Compatibility {
		t.Fatalf("IPv4 UPnP compatibility preferences = (%v, %v), want Compatibility", compat7, compat9)
	}
	if v4Gate7 == nil || v4Gate7 != primaryV6Gate7 {
		t.Fatalf("primary IPv4/IPv6 UPnP on egress 7 did not share FirewallGate: v4=%p v6=%p", v4Gate7, primaryV6Gate7)
	}
	if secondaryV6Gate7 != nil {
		t.Fatalf("secondary IPv6 router inherited primary FirewallGate: %p", secondaryV6Gate7)
	}

	// Verify pairing is independent of route family order.
	gates := make(map[string]*upnp.FirewallGate)
	boundV4, boundV6 := make(map[string]bool), make(map[string]bool)
	firstV6 := primaryFirewallGate("7", false, gates, boundV4, boundV6)
	firstV4 := primaryFirewallGate("7", true, gates, boundV4, boundV6)
	secondV6 := primaryFirewallGate("7", false, gates, boundV4, boundV6)
	secondV4 := primaryFirewallGate("7", true, gates, boundV4, boundV6)
	if firstV6 == nil || firstV6 != firstV4 || secondV6 != nil || secondV4 != nil {
		t.Fatalf("order-independent gate pairing failed: v6=%p v4=%p v6_2=%p v4_2=%p", firstV6, firstV4, secondV6, secondV4)
	}
}
