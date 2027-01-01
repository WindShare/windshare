package networkdoctor

import (
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/icepolicy"
	"github.com/windshare/windshare/connectivity/networkstate"
)

func TestSTUNSamplesUseUDPEvidenceOnPreferredInterface(t *testing.T) {
	tcp := netip.MustParseAddr("192.0.2.3")
	udp := netip.MustParseAddr("192.0.2.2")
	later := netip.MustParseAddr("192.0.2.1")
	vpn := netip.MustParseAddr("100.64.0.1")
	source := state{
		Addresses: []networkstate.Address{
			{IP: tcp, InterfaceIndex: 1}, {IP: udp, InterfaceIndex: 1}, {IP: later, InterfaceIndex: 1},
			{IP: vpn, InterfaceIndex: 2, Class: networkstate.ClassVPN},
			// The duplicate is collapsed at bind time. Its VPN route must not
			// override the preferred interface's evidence for the same IP.
			{IP: tcp, InterfaceIndex: 2, Class: networkstate.ClassVPN},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 1, Family: 4, Origin: networkstate.RoutePolicyTCP, Source: netip.PrefixFrom(tcp, 32), Metric: 1},
			{InterfaceIndex: 1, Family: 4, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(udp, 32), Metric: 100},
			{InterfaceIndex: 1, Family: 4, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(later, 32), Metric: 200},
			{InterfaceIndex: 2, Family: 4, Origin: networkstate.RouteMain},
		},
	}
	snapshot, _, err := networkstate.NewMonitor(source, 0).Poll(t.Context(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	report, plan := addresses(snapshot)
	if report[0].IP != tcp || report[0].Index != 1 || !report[0].DefaultRoute || plan.bind.Primary[0] != tcp {
		t.Fatalf("ICE preference changed: %v / %v", report, plan.bind)
	}
	bound := []netip.AddrPort{
		netip.AddrPortFrom(tcp, 1001), netip.AddrPortFrom(vpn, 1002),
		netip.AddrPortFrom(udp, 1003), netip.AddrPortFrom(later, 1004),
	}
	if got := plan.stunSamples(bound[:2]); got[0] != bound[0] {
		t.Fatalf("switched interfaces or selected an unbound source: %v", got)
	}
	samples := plan.stunSamples(bound)
	if samples[0] != bound[2] {
		t.Fatalf("expected first UDP source on preferred interface, got %v", samples)
	}
	mappedUDP := netip.AddrPortFrom(netip.AddrFrom16(udp.As16()), bound[2].Port())
	if got := plan.stunSamples([]netip.AddrPort{bound[0], mappedUDP}); got != samples {
		t.Fatalf("mapped socket lost its UDP route: got %v, want %v", got, samples)
	}
	checks := probeSTUN(t.Context(), testBinding{reachableIPv4: udp}, samples, ipv4STUNPool(t))
	if len(checks) != 1 || checks[0].Local != udp.String() || checks[0].Status != Passed {
		t.Fatalf("expected one result attributed to the sampled socket: %+v", checks)
	}
}

func ipv4STUNPool(t *testing.T) icepolicy.ICEEndpointPool {
	t.Helper()
	pool, err := icepolicy.NewICEEndpointPool([]icepolicy.Endpoint{
		{ID: "v4", Family: "ipv4", URL: "stun:203.0.113.1:3478", Enabled: true, Trust: "local"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestSTUNSamplesKeepMappedIPv4SeparateFromIPv6(t *testing.T) {
	v4 := netip.MustParseAddrPort("192.0.2.2:1001")
	mapped := netip.MustParseAddrPort("[::ffff:192.0.2.2]:1001")
	v6 := netip.MustParseAddrPort("[2001:db8::2]:1002")
	plan := socketPlan{}
	samples := plan.stunSamples([]netip.AddrPort{mapped})
	checks := probeSTUN(t.Context(), testBinding{reachableIPv4: v4.Addr()}, samples, ipv4STUNPool(t))
	if len(checks) != 1 || checks[0].Status != Passed || checks[0].Local != v4.Addr().String() {
		t.Errorf("mapped IPv4 should reach the IPv4 server: %+v", checks)
	}
	if got := plan.stunSamples([]netip.AddrPort{mapped, v6}); got != [2]netip.AddrPort{v4, v6} {
		t.Errorf("expected independent IPv4 and IPv6 sockets, got %v", got)
	}
}

func TestSTUNSamplesKeepIndependentIPv6Defaults(t *testing.T) {
	global := netip.MustParseAddrPort("[2001:db8::2]:1001")
	ula := netip.MustParseAddrPort("[fd00::2]:1002")
	source := state{Addresses: []networkstate.Address{
		{IP: global.Addr(), InterfaceIndex: 1}, {IP: ula.Addr(), InterfaceIndex: 1},
	}}
	tcp := networkstate.Route{InterfaceIndex: 1, Family: 6, Origin: networkstate.RoutePolicyTCP, Source: netip.PrefixFrom(global.Addr(), 128)}
	udp := networkstate.Route{InterfaceIndex: 1, Family: 6, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(ula.Addr(), 128)}
	main, both := tcp, tcp
	main.Origin, both.Origin = networkstate.RouteMain, networkstate.RoutePolicyUDP
	for _, tc := range []struct {
		routes []networkstate.Route
		want   netip.AddrPort
	}{
		{[]networkstate.Route{tcp}, global},
		{[]networkstate.Route{tcp, udp}, ula},
		{[]networkstate.Route{tcp, udp, main}, global},
		{[]networkstate.Route{tcp, udp, both}, global},
	} {
		source.Routes = tc.routes
		snapshot, _, err := networkstate.NewMonitor(source, 0).Poll(t.Context(), time.Now())
		if err != nil {
			t.Fatal(err)
		}
		_, plan := addresses(snapshot)
		got := plan.stunSamples([]netip.AddrPort{global, ula})
		if got[1] != tc.want {
			t.Fatalf("routes %v: expected %v, got %v", tc.routes, tc.want, got)
		}
	}
}
