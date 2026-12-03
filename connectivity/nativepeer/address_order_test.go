package nativepeer

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
)

func TestAddressSelectionInterleavesInterfacesBeforeExtraAddresses(t *testing.T) {
	inputs := []networkstate.Address{
		{InterfaceIndex: 1, IP: netip.MustParseAddr("10.0.0.2")},
		{InterfaceIndex: 2, IP: netip.MustParseAddr("192.168.1.1")},
		{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8:1::2")},
		{InterfaceIndex: 1, IP: netip.MustParseAddr("10.0.0.1")},
		{InterfaceIndex: 2, IP: netip.MustParseAddr("2001:db8:2::1")},
		{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8:1::1")},
	}
	want := []netip.Addr{
		netip.MustParseAddr("10.0.0.1"), netip.MustParseAddr("2001:db8:1::1"),
		netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("2001:db8:2::1"),
		netip.MustParseAddr("10.0.0.2"), netip.MustParseAddr("2001:db8:1::2"),
	}
	if got := selectAddresses(inputs, nil); !slices.Equal(got, want) {
		t.Fatalf("interface opportunity=%v, want %v", got, want)
	}
}

func TestAddressSelectionFiltersFakeIPAndPrioritizesRoutedPhysicalInterfaces(t *testing.T) {
	inputs := []networkstate.Address{
		// Proxy Fake-IP TUN (RFC 2544 198.18.0.0/15) must be dropped even with low metric/index.
		{InterfaceIndex: 2, Class: "vpn", IP: netip.MustParseAddr("198.18.0.1")},
		{InterfaceIndex: 2, Class: "vpn", IP: netip.MustParseAddr("198.19.255.254")},
		// Unrouted Hyper-V / WSL virtual switch with low InterfaceIndex stays eligible after routed NICs.
		{InterfaceIndex: 3, Class: "ethernet", IP: netip.MustParseAddr("172.31.192.1")},
		// Unrouted Tailscale overlay VPN stays eligible last so mesh P2P still works.
		{InterfaceIndex: 5, Class: "vpn", IP: netip.MustParseAddr("100.80.102.46")},
		{InterfaceIndex: 5, Class: "vpn", IP: netip.MustParseAddr("fd7a:115c:a1e0::1")},
		// Physical Wi-Fi with higher InterfaceIndex and default routes leads both families,
		// with global IPv6 ordered ahead of its ULA on the same interface.
		{InterfaceIndex: 12, Class: "wifi", IP: netip.MustParseAddr("fdfe::1")},
		{InterfaceIndex: 12, Class: "wifi", IP: netip.MustParseAddr("240e:390::1")},
		{InterfaceIndex: 12, Class: "wifi", IP: netip.MustParseAddr("192.168.1.10")},
	}
	routes := []networkstate.Route{
		{InterfaceIndex: 2, Family: 4, Metric: 5},
		{InterfaceIndex: 12, Family: 4, Metric: 25},
		{InterfaceIndex: 12, Family: 6, Metric: 25},
	}
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("240e:390::1"),
		netip.MustParseAddr("172.31.192.1"),
		netip.MustParseAddr("100.80.102.46"),
		netip.MustParseAddr("fd7a:115c:a1e0::1"),
		netip.MustParseAddr("fdfe::1"),
	}
	if got := selectAddresses(inputs, routes); !slices.Equal(got, want) {
		t.Fatalf("selectAddresses = %v, want %v", got, want)
	}
}

func TestAddressSelectionOrdersRoutedPhysicalAheadOfRoutedVPNAndByMetric(t *testing.T) {
	inputs := []networkstate.Address{
		{InterfaceIndex: 4, Class: "vpn", IP: netip.MustParseAddr("10.8.0.2")},
		{InterfaceIndex: 4, Class: "vpn", IP: netip.MustParseAddr("fdfe:dcba:9876::1")},
		{InterfaceIndex: 9, Class: "wifi", IP: netip.MustParseAddr("192.168.1.20")},
		{InterfaceIndex: 9, Class: "wifi", IP: netip.MustParseAddr("240e:390::1")},
		{InterfaceIndex: 11, Class: "ethernet", IP: netip.MustParseAddr("192.168.1.10")},
		// Linux-style or cellular unknown class with a default route still ranks as a routed non-VPN uplink.
		{InterfaceIndex: 7, Class: "unknown", IP: netip.MustParseAddr("2001:db8::7")},
	}
	routes := []networkstate.Route{
		{InterfaceIndex: 4, Family: 4, Metric: 5},
		{InterfaceIndex: 4, Family: 6, Metric: 0},
		{InterfaceIndex: 9, Family: 4, Metric: 35},
		{InterfaceIndex: 9, Family: 6, Metric: 286},
		{InterfaceIndex: 11, Family: 4, Metric: 15},
		{InterfaceIndex: 7, Family: 6, Metric: 20},
	}
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("2001:db8::7"),
		netip.MustParseAddr("192.168.1.20"),
		netip.MustParseAddr("240e:390::1"),
		netip.MustParseAddr("10.8.0.2"),
		netip.MustParseAddr("fdfe:dcba:9876::1"),
	}
	if got := selectAddresses(inputs, routes); !slices.Equal(got, want) {
		t.Fatalf("selectAddresses = %v, want %v", got, want)
	}
}

func TestAddressSelectionNormalizesMappedIPv4AndIgnoresInvalidRouteIndex(t *testing.T) {
	mappedV4 := netip.MustParseAddr("::ffff:192.168.1.10")
	inputs := []networkstate.Address{
		// Unindexed address must not inherit an ECMP/invalid route with InterfaceIndex 0.
		{InterfaceIndex: 0, Class: "unknown", IP: netip.MustParseAddr("10.0.0.5")},
		// IPv4-mapped IPv6 must be normalized to IPv4 and matched to the IPv4 route.
		{InterfaceIndex: 6, Class: "wifi", IP: mappedV4},
		{InterfaceIndex: 6, Class: "wifi", IP: netip.MustParseAddr("240e:390::6")},
	}
	routes := []networkstate.Route{
		{InterfaceIndex: 0, Family: 4, Metric: 0},
		{InterfaceIndex: -1, Family: 6, Metric: 0},
		{InterfaceIndex: 6, Family: 4, Metric: 25},
	}
	got := selectAddresses(inputs, routes)
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("240e:390::6"),
		netip.MustParseAddr("10.0.0.5"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("selectAddresses = %v, want %v", got, want)
	}
	if !got[0].Is4() || got[0].Is4In6() {
		t.Fatalf("expected unmapped IPv4 at index 0, got %v (is4=%v is4in6=%v)", got[0], got[0].Is4(), got[0].Is4In6())
	}
}

func TestAddressSelectionDeprioritizesUnroutedVPNWithoutDroppingIt(t *testing.T) {
	// Mirrors macOS / source_other.go where OS routes are unavailable and utun*
	// interfaces are classified as "vpn" via FlagPointToPoint.
	inputs := []networkstate.Address{
		{InterfaceIndex: 4, Class: "vpn", IP: netip.MustParseAddr("100.80.102.46")},
		{InterfaceIndex: 4, Class: "vpn", IP: netip.MustParseAddr("fd7a:115c:a1e0::1")},
		{InterfaceIndex: 14, Class: "unknown", IP: netip.MustParseAddr("192.168.1.20")},
	}
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.20"),
		netip.MustParseAddr("100.80.102.46"),
		netip.MustParseAddr("fd7a:115c:a1e0::1"),
	}
	if got := selectAddresses(inputs, nil); !slices.Equal(got, want) {
		t.Fatalf("selectAddresses = %v, want %v", got, want)
	}
}
