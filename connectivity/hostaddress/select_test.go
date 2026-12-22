package hostaddress

import (
	"fmt"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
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
	routes := []networkstate.Route{
		{InterfaceIndex: 1, Family: 4}, {InterfaceIndex: 1, Family: 6},
		{InterfaceIndex: 2, Family: 4}, {InterfaceIndex: 2, Family: 6},
	}
	if got := Select(inputs, routes); !slices.Equal(got, want) {
		t.Fatalf("interface opportunity=%v, want %v", got, want)
	}
}

func TestAddressSelectionFiltersFakeIPAndPrioritizesRoutedPhysicalInterfaces(t *testing.T) {
	inputs := []networkstate.Address{
		// Proxy Fake-IP TUN (RFC 2544 198.18.0.0/15) must be dropped even with low metric/index.
		{InterfaceIndex: 2, Class: "vpn", IP: netip.MustParseAddr("198.18.0.1")},
		{InterfaceIndex: 2, Class: "vpn", IP: netip.MustParseAddr("198.19.255.254")},
		// Unrouted Hyper-V / WSL virtual switch with low InterfaceIndex stays eligible behind overlay VPNs.
		{InterfaceIndex: 3, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.31.192.1")},
		// Unrouted direct physical Ethernet LAN stays ahead of overlay VPNs and virtual switches.
		{InterfaceIndex: 4, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("10.10.0.1")},
		// Unrouted Tailscale overlay VPN leads virtual switches so mesh P2P works even with many bridges.
		{InterfaceIndex: 5, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("100.80.102.46")},
		{InterfaceIndex: 5, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("fd7a:115c:a1e0::1")},
		// Physical Wi-Fi with higher InterfaceIndex and default routes leads both families,
		// with global IPv6 ordered ahead of its ULA on the same interface.
		{InterfaceIndex: 12, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("fdfe::1")},
		{InterfaceIndex: 12, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("240e:390::1")},
		{InterfaceIndex: 12, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("192.168.1.10")},
	}
	routes := []networkstate.Route{
		{InterfaceIndex: 2, Family: 4, Metric: 5},
		{InterfaceIndex: 12, Family: 4, Metric: 25},
		{InterfaceIndex: 12, Family: 6, Metric: 25},
	}
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("240e:390::1"),
		netip.MustParseAddr("10.10.0.1"),
		netip.MustParseAddr("100.80.102.46"),
		netip.MustParseAddr("fd7a:115c:a1e0::1"),
		netip.MustParseAddr("fdfe::1"),
		netip.MustParseAddr("172.31.192.1"),
	}
	if got := Select(inputs, routes); !slices.Equal(got, want) {
		t.Fatalf("Select = %v, want %v", got, want)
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
	if got := Select(inputs, routes); !slices.Equal(got, want) {
		t.Fatalf("Select = %v, want %v", got, want)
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
	got := Select(inputs, routes)
	want := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("10.0.0.5"),
		netip.MustParseAddr("240e:390::6"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Select = %v, want %v", got, want)
	}
	if !got[0].Is4() || got[0].Is4In6() {
		t.Fatalf("expected unmapped IPv4 at index 0, got %v (is4=%v is4in6=%v)", got[0], got[0].Is4(), got[0].Is4In6())
	}
}

func TestAddressSelectionDeprioritizesUnroutedVPNWithoutDroppingIt(t *testing.T) {
	// Mirrors unsupported platforms (source_other.go) where OS routes are
	// unavailable and point-to-point tunnel interfaces are classified as "vpn".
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
	if got := Select(inputs, nil); !slices.Equal(got, want) {
		t.Fatalf("Select = %v, want %v", got, want)
	}
}

func TestAddressSelectionPreventsVirtualBridgesFromEvictingOverlayVPN(t *testing.T) {
	inputs := []networkstate.Address{
		{InterfaceIndex: 2, Class: networkstate.ClassUnknown, IP: netip.MustParseAddr("192.168.1.10")},
		{InterfaceIndex: 2, Class: networkstate.ClassUnknown, IP: netip.MustParseAddr("240e:390::10")},
	}
	// Simulate 20 Docker/Hyper-V/WSL virtual bridges with lower InterfaceIndex than overlays.
	for i := range 20 {
		inputs = append(inputs, networkstate.Address{
			InterfaceIndex: 3 + i,
			Class:          networkstate.ClassVirtual,
			IP:             netip.MustParseAddr(fmt.Sprintf("172.%d.0.1", 17+i)),
		})
	}
	tailscaleV4 := netip.MustParseAddr("100.80.102.46")
	tailscaleV6 := netip.MustParseAddr("fd7a:115c:a1e0::1")
	wireguardV4 := netip.MustParseAddr("10.100.0.2")
	inputs = append(inputs,
		networkstate.Address{InterfaceIndex: 30, Class: networkstate.ClassVPN, IP: tailscaleV4},
		networkstate.Address{InterfaceIndex: 30, Class: networkstate.ClassVPN, IP: tailscaleV6},
		networkstate.Address{InterfaceIndex: 31, Class: networkstate.ClassVPN, IP: wireguardV4},
	)
	routes := []networkstate.Route{
		{InterfaceIndex: 2, Family: 4, Metric: 100},
		{InterfaceIndex: 2, Family: 6, Metric: 100},
	}

	got := Select(inputs, routes)
	if len(got) != socketauthority.MaxAddressesPerPath {
		t.Fatalf("len(Select) = %d, want %d", len(got), socketauthority.MaxAddressesPerPath)
	}
	wantPrefix := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("240e:390::10"),
		tailscaleV4,
		tailscaleV6,
		wireguardV4,
	}
	if !slices.Equal(got[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("prefix = %v, want %v (full=%v)", got[:len(wantPrefix)], wantPrefix, got)
	}
}

func TestAddressSelectionKeepsSecondaryPrimaryIPsAheadOfVirtualBridges(t *testing.T) {
	t.Run("secondary-primary-ips-survive-many-virtual-bridges", func(t *testing.T) {
		inputs := []networkstate.Address{
			// Routed physical NIC with multiple IPv4 subnets and dual GUA + ULA IPv6.
			{InterfaceIndex: 25, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("192.168.1.10")},
			{InterfaceIndex: 25, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("10.0.0.5")},
			{InterfaceIndex: 25, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("fdfe::1")},
			{InterfaceIndex: 25, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("240e:390::2")},
			{InterfaceIndex: 25, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("240e:390::1")},
			// Overlay VPN still gets Round 0 ahead of the physical NIC's Round 1+ extras.
			{InterfaceIndex: 30, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("100.80.102.46")},
			{InterfaceIndex: 30, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("fd7a:115c:a1e0::1")},
		}
		for i := range 20 {
			inputs = append(inputs, networkstate.Address{
				InterfaceIndex: 2 + i,
				Class:          networkstate.ClassVirtual,
				IP:             netip.MustParseAddr(fmt.Sprintf("172.%d.0.1", 17+i)),
			})
		}
		routes := []networkstate.Route{
			{InterfaceIndex: 25, Family: 4, Metric: 25},
			{InterfaceIndex: 25, Family: 6, Metric: 25},
		}

		got := Select(inputs, routes)
		if len(got) != socketauthority.MaxAddressesPerPath {
			t.Fatalf("len(Select) = %d, want %d", len(got), socketauthority.MaxAddressesPerPath)
		}
		wantPrefix := []netip.Addr{
			// Phase 1 Round 0: routed Wi-Fi v4/v6 + overlay VPN v4/v6.
			netip.MustParseAddr("10.0.0.5"),
			netip.MustParseAddr("240e:390::1"),
			netip.MustParseAddr("100.80.102.46"),
			netip.MustParseAddr("fd7a:115c:a1e0::1"),
			// Phase 1 Round 1 & 2: remaining routed Wi-Fi IPs before any Tier 5 bridge.
			netip.MustParseAddr("192.168.1.10"),
			netip.MustParseAddr("240e:390::2"),
			netip.MustParseAddr("fdfe::1"),
			// Phase 2 fallback: unrouted virtual bridges fill remaining slots.
			netip.MustParseAddr("172.17.0.1"),
		}
		if !slices.Equal(got[:len(wantPrefix)], wantPrefix) {
			t.Fatalf("prefix = %v, want %v (full=%v)", got[:len(wantPrefix)], wantPrefix, got)
		}
	})

	t.Run("virtual-only-host-still-uses-fallback-pool", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 3, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.17.0.1")},
			{InterfaceIndex: 4, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.18.0.1")},
		}
		want := []netip.Addr{
			netip.MustParseAddr("172.17.0.1"),
			netip.MustParseAddr("172.18.0.1"),
		}
		if got := Select(inputs, nil); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})

	t.Run("saturated-primary-pool-excludes-unrouted-virtual-fallback", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 2, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.17.0.1")},
		}
		for i := 1; i <= socketauthority.MaxAddressesPerPath; i++ {
			inputs = append(inputs, networkstate.Address{
				InterfaceIndex: 10,
				Class:          networkstate.ClassEthernet,
				IP:             netip.MustParseAddr(fmt.Sprintf("192.168.1.%d", i)),
			})
		}
		routes := []networkstate.Route{{InterfaceIndex: 10, Family: 4, Metric: 15}}
		got := Select(inputs, routes)
		if len(got) != socketauthority.MaxAddressesPerPath {
			t.Fatalf("len(Select) = %d, want %d", len(got), socketauthority.MaxAddressesPerPath)
		}
		if slices.Contains(got, netip.MustParseAddr("172.17.0.1")) {
			t.Fatalf("unrouted virtual address entered saturated primary pool: %v", got)
		}
	})
}

func TestAddressSelectionPreservesRoutedVirtualBridgeAndOfflineOrVPNEscapedLAN(t *testing.T) {
	t.Run("routed-bridge-uplink-leads", func(t *testing.T) {
		// Linux KVM/Proxmox hosts often place their primary default route on br0.
		inputs := []networkstate.Address{
			{InterfaceIndex: 2, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("192.168.1.2")},
			{InterfaceIndex: 3, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.17.0.1")},
			{InterfaceIndex: 4, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("100.80.102.46")},
		}
		routes := []networkstate.Route{
			{InterfaceIndex: 2, Family: 4, Metric: 50},
		}
		want := []netip.Addr{
			netip.MustParseAddr("192.168.1.2"),
			netip.MustParseAddr("100.80.102.46"),
			netip.MustParseAddr("172.17.0.1"),
		}
		if got := Select(inputs, routes); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})

	t.Run("offline-lan-orders-physical-then-vpn-then-virtual", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 2, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.17.0.1")},
			{InterfaceIndex: 3, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("100.80.102.46")},
			{InterfaceIndex: 4, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("10.0.0.2")},
		}
		want := []netip.Addr{
			netip.MustParseAddr("10.0.0.2"),
			netip.MustParseAddr("100.80.102.46"),
			netip.MustParseAddr("172.17.0.1"),
		}
		if got := Select(inputs, nil); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})

	t.Run("full-tunnel-vpn-keeps-unrouted-physical-lan-ahead-of-unrouted-vpn", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 2, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("172.17.0.1")},
			{InterfaceIndex: 3, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("10.8.0.2")},
			{InterfaceIndex: 4, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("100.80.102.46")},
			{InterfaceIndex: 5, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("192.168.1.50")},
		}
		routes := []networkstate.Route{
			{InterfaceIndex: 3, Family: 4, Metric: 1},
		}
		want := []netip.Addr{
			netip.MustParseAddr("10.8.0.2"),
			netip.MustParseAddr("192.168.1.50"),
			netip.MustParseAddr("100.80.102.46"),
			netip.MustParseAddr("172.17.0.1"),
		}
		if got := Select(inputs, routes); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})
}

func TestAddressSelectionScopesFakeIPFilterToVPNAndRanksRFC2544AsNonGlobal(t *testing.T) {
	t.Run("retains-non-vpn-rfc2544-and-drops-vpn-fake-ip", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("198.18.0.1")},
			{InterfaceIndex: 2, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("::ffff:198.18.0.5")},
			{InterfaceIndex: 3, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("198.18.10.2")},
			{InterfaceIndex: 4, Class: networkstate.ClassWiFi, IP: netip.MustParseAddr("198.19.10.3")},
			{InterfaceIndex: 5, Class: networkstate.ClassUnknown, IP: netip.MustParseAddr("198.18.20.4")},
			{InterfaceIndex: 6, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("198.18.30.5")},
		}
		routes := []networkstate.Route{
			{InterfaceIndex: 2, Family: 4, Metric: 1},
			{InterfaceIndex: 3, Family: 4, Metric: 20},
		}
		want := []netip.Addr{
			netip.MustParseAddr("198.18.10.2"),
			netip.MustParseAddr("198.19.10.3"),
			netip.MustParseAddr("198.18.20.4"),
			netip.MustParseAddr("198.18.30.5"),
		}
		if got := Select(inputs, routes); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})

	t.Run("retains-sole-physical-rfc2544-address", func(t *testing.T) {
		only := netip.MustParseAddr("198.18.0.10")
		inputs := []networkstate.Address{
			{InterfaceIndex: 3, Class: networkstate.ClassEthernet, IP: only},
		}
		want := []netip.Addr{only}
		if got := Select(inputs, nil); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})

	t.Run("ranks-rfc2544-behind-global-and-ahead-of-link-local", func(t *testing.T) {
		inputs := []networkstate.Address{
			{InterfaceIndex: 3, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("169.254.1.2")},
			{InterfaceIndex: 3, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("198.18.0.10")},
			{InterfaceIndex: 3, Class: networkstate.ClassEthernet, IP: netip.MustParseAddr("203.0.113.10")},
		}
		want := []netip.Addr{
			netip.MustParseAddr("203.0.113.10"),
			netip.MustParseAddr("198.18.0.10"),
			netip.MustParseAddr("169.254.1.2"),
		}
		if got := Select(inputs, nil); !slices.Equal(got, want) {
			t.Fatalf("Select = %v, want %v", got, want)
		}
	})
}

func TestBoundSourceKeepsItsSlotWithoutDisplacingGeneralDefaults(t *testing.T) {
	primary := netip.MustParseAddr("2001:db8::1")
	bound := netip.MustParseAddr("192.168.1.200")
	lan := netip.MustParseAddr("192.168.1.2")
	inputs := []networkstate.Address{
		{InterfaceIndex: 1, IP: lan},
		{InterfaceIndex: 1, IP: bound},
		{InterfaceIndex: 2, IP: primary},
	}
	routes := []networkstate.Route{
		{InterfaceIndex: 1, Family: 4, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(bound, bound.BitLen())},
		{InterfaceIndex: 2, Family: 6, Metric: ^uint32(0)},
	}
	if got := Select(inputs, routes); !slices.Equal(got, []netip.Addr{primary, bound, lan}) {
		t.Fatalf("mixed defaults = %v", got)
	}
	// Routers for an excluded source must not promote unrelated addresses.
	inputs = append(inputs[:1], networkstate.Address{InterfaceIndex: 3, IP: netip.MustParseAddr("192.168.2.1"), Class: networkstate.ClassWiFi})
	if got := Candidates(inputs, routes).Primary; len(got) != 2 || got[0].InterfaceIndex != 3 {
		t.Fatalf("orphaned source: %v", got)
	}
}

func TestPolicyOnlyIPv6SurvivesSnapshotAndSocketSelection(t *testing.T) {
	source := netip.MustParseAddr("2001:db8:1::7")
	observer := networkstate.Observer{}
	snap, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{{InterfaceIndex: 4, IP: source}, {InterfaceIndex: 4, IP: netip.MustParseAddr("2001:db8:2::7")}},
		Routes:    []networkstate.Route{{InterfaceIndex: 4, Family: 6, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(source, source.BitLen())}},
	}, time.Now())
	plan := Candidates(snap.Addresses(), snap.Routes()).SocketPlan()
	if !slices.Equal(plan.Primary, []netip.Addr{source}) || plan.HostOnly != netip.MustParseAddr("2001:db8:2::7") {
		t.Fatalf("IPv6 socket plan = %v", plan)
	}
	authority := socketauthority.New(socketauthority.Config{})
	if _, err := authority.Request([16]byte{1}, snap.GenerationID(), [16]byte{2}, plan); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyUplinkProtectsSiblingLANFromVirtualBridges(t *testing.T) {
	const uplink = 40
	v6 := netip.MustParseAddr("2001:db8:1::5")
	lan := netip.MustParseAddr("192.168.10.5")
	addresses := []networkstate.Address{
		{InterfaceIndex: uplink, Class: networkstate.ClassVirtual, IP: v6},
		{InterfaceIndex: uplink, Class: networkstate.ClassVirtual, IP: lan},
	}
	for i := 1; i <= socketauthority.MaxAddressesPerPath; i++ {
		addresses = append(addresses, networkstate.Address{InterfaceIndex: i, Class: networkstate.ClassVirtual,
			IP: netip.AddrFrom4([4]byte{172, 16, byte(i), 1})})
	}
	route := networkstate.Route{InterfaceIndex: uplink, Family: 6, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(v6, v6.BitLen())}
	got := Select(addresses, []networkstate.Route{route})
	if len(got) != socketauthority.MaxAddressesPerPath || got[0] != v6 || got[1] != lan || route.AppliesTo(uplink, lan) {
		t.Fatalf("routed bridge lost its LAN or granted it a default: %v", got)
	}
	if got := Select(addresses[1:], []networkstate.Route{route}); slices.Contains(got, lan) {
		t.Fatalf("absent policy source promoted the bridge: %v", got)
	}
}

func TestPublicPolicyIPv6LeadsULAAndKeepsAFamilySlot(t *testing.T) {
	public := netip.MustParseAddr("2001:db8:1::5")
	ula := netip.MustParseAddr("fd00::5")
	const nic = 42
	addresses := []networkstate.Address{{InterfaceIndex: nic, IP: ula}, {InterfaceIndex: nic, IP: public}}
	routes := []networkstate.Route{
		{InterfaceIndex: nic, Family: 6, Source: netip.MustParsePrefix("fd00::/64")},
		{InterfaceIndex: nic, Family: 6, Source: netip.PrefixFrom(public, 128), Origin: networkstate.RoutePolicyUDP, Metric: 100},
	}
	if got := Select(addresses, routes); !slices.Equal(got, []netip.Addr{public, ula}) {
		t.Fatal(got)
	}
	for i := 1; i <= socketauthority.MaxAddressesPerPath; i++ {
		addresses = append(addresses, networkstate.Address{InterfaceIndex: i, IP: netip.AddrFrom4([4]byte{10, 0, byte(i), 2})})
		routes = append(routes, networkstate.Route{InterfaceIndex: i, Family: 4})
	}
	for _, input := range [][]networkstate.Address{addresses, addresses[1:]} {
		if got := Select(input, routes); len(got) != socketauthority.MaxAddressesPerPath || got[1] != public {
			t.Fatal(got)
		}
	}
}

func TestUnconfirmedIPv6UsesOnlyOneSpareSlot(t *testing.T) {
	a := netip.MustParseAddr("2001:db8:1::5")
	b := netip.MustParseAddr("2001:db8:2::5")
	v4 := netip.MustParseAddr("192.168.1.5")
	input := []networkstate.Address{{InterfaceIndex: 7, IP: v4}, {InterfaceIndex: 7, IP: b}, {InterfaceIndex: 7, IP: a}}
	routes := []networkstate.Route{{InterfaceIndex: 7, Family: 4}}
	got := Candidates(input, routes)
	if len(got.Primary) != 1 || got.Primary[0].IP != v4 || got.HostOnly.IP != a {
		t.Fatalf("unexpected plan %+v", got)
	}
	slices.Reverse(input)
	if again := Candidates(input, routes); again.HostOnly != got.HostOnly {
		t.Fatal(again)
	}
	for i := 1; i < socketauthority.MaxAddressesPerPath; i++ {
		input = append(input, networkstate.Address{InterfaceIndex: 7, IP: netip.AddrFrom4([4]byte{192, 168, 2, byte(i)})})
	}
	got = Candidates(input, routes)
	if len(got.Primary) != socketauthority.MaxAddressesPerPath || got.HostOnly.IP.IsValid() {
		t.Fatalf("standby displaced primary: %v", got)
	}
}

func TestUnroutedVirtualIPv6UsesOnlySpareLANCapacity(t *testing.T) {
	const limit = socketauthority.MaxAddressesPerPath
	bridge := networkstate.Address{InterfaceIndex: 2, Class: networkstate.ClassVirtual, IP: netip.MustParseAddr("2001:db8::2")}
	addresses := []networkstate.Address{bridge}
	for i := 1; i <= limit; i++ {
		addresses = append(addresses, networkstate.Address{
			InterfaceIndex: 1, Class: networkstate.ClassEthernet, IP: netip.AddrFrom4([4]byte{192, 168, 1, byte(i)}),
		})
	}

	full := Candidates(addresses, nil)
	if len(full.Primary) != limit || full.HostOnly.IP.IsValid() {
		t.Fatalf("unrouted bridge displaced a LAN address: %+v", full)
	}
	spare := Candidates(addresses[:limit], nil)
	if len(spare.Primary) != limit-1 || spare.HostOnly.IP != bridge.IP {
		t.Fatalf("unused slot should allow a host-only bridge address: %+v", spare)
	}
}

func TestPolicyTransportDoesNotChooseBetweenInterfaces(t *testing.T) {
	a := netip.MustParseAddr("192.168.1.2")
	b := netip.MustParseAddr("192.168.2.2")
	addresses := []networkstate.Address{{IP: a, InterfaceIndex: 1}, {IP: b, InterfaceIndex: 2}}
	routes := []networkstate.Route{
		{Family: 4, InterfaceIndex: 1, Origin: networkstate.RoutePolicyUDP, Source: netip.PrefixFrom(a, 32), Metric: 100},
		{Family: 4, InterfaceIndex: 2, Origin: networkstate.RoutePolicyTCP, Source: netip.PrefixFrom(b, 32), Metric: 5},
	}
	if got := Select(addresses, routes); !slices.Equal(got, []netip.Addr{b, a}) {
		t.Fatal(got)
	}
}
