package networkstate

import (
	"math"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestWindowsDefaultRoutes(t *testing.T) {
	t.Run("on-link IPv4 default with AF_UNSPEC next hop keeps IPv4 family", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{index: 7, family: 4}: 5}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   0,
				NextHop:        netip.Addr{}, // AF_UNSPEC
				ValidLifetime:  3600,
				Metric:         0,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{{InterfaceIndex: 7, Family: 4, Metric: 5}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("on-link unspecified gateways normalize to invalid addr", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 7, family: 4}: 5,
			{index: 7, family: 6}: 10,
		}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("0.0.0.0"),
				ValidLifetime:  3600,
				Metric:         1,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("::"),
				NextHop:        netip.MustParseAddr("::"),
				ValidLifetime:  3600,
				Metric:         2,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{
			{InterfaceIndex: 7, Family: 4, Metric: 6},
			{InterfaceIndex: 7, Family: 6, Metric: 12},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("inactive or loopback adapters are filtered out", func(t *testing.T) {
		// Only Wi-Fi (index 5) is active; disconnected Ethernet (index 2) and loopback (index 1) are absent.
		metrics := map[windowsAdapterMetricKey]uint32{{index: 5, family: 4}: 35}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 2,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{{
			InterfaceIndex: 5,
			Gateway:        netip.MustParseAddr("192.168.1.1"),
			Family:         4,
			Metric:         45,
		}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("loopback multicast and mismatched-family gateways are rejected", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 5, family: 4}: 20,
			{index: 5, family: 6}: 20,
		}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("127.0.0.1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("224.0.0.1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("::"),
				NextHop:        netip.MustParseAddr("::1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("::"),
				NextHop:        netip.MustParseAddr("ff02::1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("fe80::1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("::ffff:192.0.2.1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("::"),
				NextHop:        netip.MustParseAddr("::ffff:192.0.2.1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.Addr{}, // unknown destination family
				NextHop:        netip.MustParseAddr("fe80::1"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("10.0.0.0"), // non-unspecified destination
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
			},
		}
		if got := collectWindowsDefaultRoutes(rows, metrics); len(got) != 0 {
			t.Fatalf("got %+v, want empty", got)
		}
	})

	t.Run("link-local IPv6 gateway zone and saturating metric addition", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{index: 9, family: 6}: 50}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 9,
				Destination:    netip.MustParseAddr("::"),
				NextHop:        netip.MustParseAddr("fe80::1"),
				ValidLifetime:  3600,
				Metric:         math.MaxUint32 - 5,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{{
			InterfaceIndex: 9,
			Gateway:        netip.MustParseAddr("fe80::1%9"),
			Family:         6,
			Metric:         math.MaxUint32,
		}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("IPv4 link-local gateway is preserved", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{index: 8, family: 4}: 10}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 8,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("169.254.1.1"),
				ValidLifetime:  3600,
				Metric:         5,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{{
			InterfaceIndex: 8,
			Gateway:        netip.MustParseAddr("169.254.1.1"),
			Family:         4,
			Metric:         15,
		}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("observer snapshot and egress view reflect filtered Windows routes", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 5, family: 4}: 35,
			{index: 7, family: 4}: 5,
		}
		rows := []windowsForwardRow{
			// Disconnected Ethernet (index 2) not in active metrics.
			{
				InterfaceIndex: 2,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			// Active Wi-Fi (index 5).
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			// Active on-link IPv4 VPN (index 7) with AF_UNSPEC next hop.
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				NextHop:        netip.Addr{},
				ValidLifetime:  3600,
				Metric:         0,
			},
		}
		var obs Observer
		snap, changed := obs.Observe(State{
			Addresses: []Address{
				{IP: netip.MustParseAddr("192.168.1.50"), InterfaceIndex: 5, InterfaceName: "Wi-Fi", Class: ClassWiFi},
				{IP: netip.MustParseAddr("10.8.0.2"), InterfaceIndex: 7, InterfaceName: "WireGuard", Class: ClassVPN},
				// Global IPv6 on index 7 with NO IPv6 default route.
				{IP: netip.MustParseAddr("2001:db8::7"), InterfaceIndex: 7, InterfaceName: "WireGuard", Class: ClassVPN},
			},
			Routes: collectWindowsDefaultRoutes(rows, metrics),
		}, now)
		if !changed {
			t.Fatal("expected initial snapshot")
		}
		wantRoutes := []Route{
			{InterfaceIndex: 7, Family: 4, Metric: 5},
			{InterfaceIndex: 5, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: 45},
		}
		if got := snap.Routes(); !slices.Equal(got, wantRoutes) {
			t.Fatalf("Snapshot.Routes() = %+v, want %+v", got, wantRoutes)
		}
		// Global IPv6 on index 7 must NOT be retained in egressView (no IPv6 default route).
		egress := snap.State().egressView()
		for _, a := range egress.Addresses {
			if a.IP == netip.MustParseAddr("2001:db8::7") {
				t.Fatalf("unrouted global IPv6 %s leaked into egressView via misclassified IPv4 route", a.IP)
			}
		}
	})
}

func TestWindowsDefaultRoutesEdgeCases(t *testing.T) {
	// Active adapter with metric 0 must be kept, while zero-index, non-default,
	// expired, and loopback-flagged rows are dropped.
	metrics := map[windowsAdapterMetricKey]uint32{
		{index: 0, family: 4}: 0,
		{index: 3, family: 4}: 0,
	}
	rows := []windowsForwardRow{
		{
			InterfaceIndex: 0,
			Destination:    netip.MustParseAddr("0.0.0.0"),
			NextHop:        netip.MustParseAddr("192.168.1.1"),
			ValidLifetime:  3600,
		},
		{
			InterfaceIndex: 3,
			Destination:    netip.MustParseAddr("0.0.0.0"),
			PrefixLength:   24,
			NextHop:        netip.MustParseAddr("192.168.1.1"),
			ValidLifetime:  3600,
		},
		{
			InterfaceIndex: 3,
			Destination:    netip.MustParseAddr("0.0.0.0"),
			NextHop:        netip.MustParseAddr("192.168.1.1"),
			ValidLifetime:  0,
		},
		{
			InterfaceIndex: 3,
			Destination:    netip.MustParseAddr("0.0.0.0"),
			NextHop:        netip.MustParseAddr("192.168.1.1"),
			ValidLifetime:  3600,
			Loopback:       1,
		},
		{
			InterfaceIndex: 3,
			Destination:    netip.MustParseAddr("0.0.0.0"),
			NextHop:        netip.MustParseAddr("192.168.1.1"),
			ValidLifetime:  3600,
			Metric:         12,
		},
	}
	got := collectWindowsDefaultRoutes(rows, metrics)
	want := []Route{{
		InterfaceIndex: 3,
		Gateway:        netip.MustParseAddr("192.168.1.1"),
		Family:         4,
		Metric:         12,
	}}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWindowsSplitDefaultRoutes(t *testing.T) {
	t.Run("complementary IPv4 and IPv6 /1 split-default pairs are recognized", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 5, family: 4}: 35,
			{index: 7, family: 4}: 5,
			{index: 7, family: 6}: 10,
		}
		rows := []windowsForwardRow{
			// Physical Wi-Fi /0 default.
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   0,
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			// On-link IPv4 VPN /1 halves (mixing AF_UNSPEC and 0.0.0.0 on-link next hops).
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.Addr{},
				ValidLifetime:  3600,
				Metric:         0,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("0.0.0.0"),
				ValidLifetime:  3600,
				Metric:         0,
			},
			// On-link IPv6 VPN /1 halves.
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("::"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("::"),
				ValidLifetime:  3600,
				Metric:         2,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("8000::"),
				PrefixLength:   1,
				NextHop:        netip.Addr{},
				ValidLifetime:  3600,
				Metric:         2,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{
			{InterfaceIndex: 5, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: 45},
			{InterfaceIndex: 7, Family: 4, Metric: 5},
			{InterfaceIndex: 7, Family: 6, Metric: 12},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("observer egressView and EgressGenerationID track IPv6 VPN with /1 split defaults", func(t *testing.T) {
		now := time.Unix(1_700_000_000, 0)
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 5, family: 4}: 35,
			{index: 7, family: 6}: 5,
		}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 5,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   0,
				NextHop:        netip.MustParseAddr("192.168.1.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("::"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("::"),
				ValidLifetime:  3600,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("8000::"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("::"),
				ValidLifetime:  3600,
			},
		}
		routes := collectWindowsDefaultRoutes(rows, metrics)
		var obs Observer
		snap1, changed := obs.Observe(State{
			Addresses: []Address{
				{IP: netip.MustParseAddr("192.168.1.50"), InterfaceIndex: 5, InterfaceName: "Wi-Fi", Class: ClassWiFi},
				{IP: netip.MustParseAddr("2001:db8:2::2"), InterfaceIndex: 7, InterfaceName: "Wintun", Class: ClassVPN},
			},
			Routes: routes,
		}, now)
		if !changed {
			t.Fatal("expected initial snapshot")
		}
		if !slices.ContainsFunc(snap1.State().egressView().Addresses, func(a Address) bool {
			return a.IP == netip.MustParseAddr("2001:db8:2::2")
		}) {
			t.Fatalf("expected VPN global IPv6 in egressView, got routes=%+v", snap1.Routes())
		}
		snap2, changed := obs.Observe(State{
			Addresses: []Address{
				{IP: netip.MustParseAddr("192.168.1.50"), InterfaceIndex: 5, InterfaceName: "Wi-Fi", Class: ClassWiFi},
				{IP: netip.MustParseAddr("2001:db8:2::3"), InterfaceIndex: 7, InterfaceName: "Wintun", Class: ClassVPN},
			},
			Routes: routes,
		}, now.Add(time.Second))
		if !changed {
			t.Fatal("expected updated snapshot")
		}
		if snap2.EgressGenerationID() <= snap1.EgressGenerationID() {
			t.Fatalf("EgressGenerationID did not advance: %d -> %d", snap1.EgressGenerationID(), snap2.EgressGenerationID())
		}
	})

	t.Run("gateway-backed /1 pairs preserve IPv4 gateway, IPv6 link-local zone, and combined metrics", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 7, family: 4}: 5,
			{index: 9, family: 6}: 50,
		}
		rows := []windowsForwardRow{
			// Duplicate lower half with higher then lower metric; upper half has metric 20.
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         30,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         20,
			},
			// IPv6 link-local gateway with saturating metric addition.
			{
				InterfaceIndex: 9,
				Destination:    netip.MustParseAddr("::"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("fe80::1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			{
				InterfaceIndex: 9,
				Destination:    netip.MustParseAddr("8000::"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("fe80::1"),
				ValidLifetime:  3600,
				Metric:         math.MaxUint32 - 5,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{
			{
				InterfaceIndex: 7,
				Gateway:        netip.MustParseAddr("10.8.0.1"),
				Family:         4,
				Metric:         25, // max(min(35, 15), 25)
			},
			{
				InterfaceIndex: 9,
				Gateway:        netip.MustParseAddr("fe80::1%9"),
				Family:         6,
				Metric:         math.MaxUint32,
			},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("duplicate upper half keeps the minimum metric", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 7, family: 4}: 5,
		}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			// Duplicate upper halves: higher, then lower, then higher again.
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         40,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         20,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         50,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{
			{
				InterfaceIndex: 7,
				Gateway:        netip.MustParseAddr("10.8.0.1"),
				Family:         4,
				Metric:         25, // max(15, min(45, 25, 55))
			},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("/0 and complete /1 pair on the same family, interface, and gateway are both kept", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 7, family: 4}: 5,
		}
		rows := []windowsForwardRow{
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   0,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         30,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("0.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         10,
			},
			{
				InterfaceIndex: 7,
				Destination:    netip.MustParseAddr("128.0.0.0"),
				PrefixLength:   1,
				NextHop:        netip.MustParseAddr("10.8.0.1"),
				ValidLifetime:  3600,
				Metric:         20,
			},
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{
			{InterfaceIndex: 7, Gateway: netip.MustParseAddr("10.8.0.1"), Family: 4, Metric: 35},
			{InterfaceIndex: 7, Gateway: netip.MustParseAddr("10.8.0.1"), Family: 4, Metric: 25},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("incomplete, mismatched, malformed, and ineligible /1 routes are rejected", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{
			{index: 7, family: 4}: 5,
			{index: 8, family: 4}: 5,
			{index: 7, family: 6}: 5,
			{index: 8, family: 6}: 5,
		}
		cases := []struct {
			name string
			rows []windowsForwardRow
		}{
			{
				name: "lower IPv4 half alone",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "upper IPv4 half alone",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "lower IPv6 half alone",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("::"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "upper IPv6 half alone",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("8000::"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "mismatched interface index",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 8, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "mismatched gateway",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, NextHop: netip.MustParseAddr("10.8.0.1"), ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, NextHop: netip.MustParseAddr("10.8.0.2"), ValidLifetime: 3600},
				},
			},
			{
				name: "gateway-backed half does not pair with on-link half",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, NextHop: netip.MustParseAddr("10.8.0.1"), ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, NextHop: netip.MustParseAddr("0.0.0.0"), ValidLifetime: 3600},
				},
			},
			{
				name: "mismatched IP families",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("8000::"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "non-canonical /1 destinations with host bits set",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.1"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.1"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("192.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("::1"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("8000::1"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("c000::"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("::ffff:0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "expired or loopback upper half prevents pairing",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, ValidLifetime: 0},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, ValidLifetime: 3600, Loopback: 1},
				},
			},
			{
				name: "inactive adapter /1 pair is rejected",
				rows: []windowsForwardRow{
					{InterfaceIndex: 99, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
					{InterfaceIndex: 99, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 1, ValidLifetime: 3600},
				},
			},
			{
				name: "longer prefixes are rejected",
				rows: []windowsForwardRow{
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("0.0.0.0"), PrefixLength: 2, ValidLifetime: 3600},
					{InterfaceIndex: 7, Destination: netip.MustParseAddr("128.0.0.0"), PrefixLength: 2, ValidLifetime: 3600},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if got := collectWindowsDefaultRoutes(tc.rows, metrics); len(got) != 0 {
					t.Fatalf("got %+v, want empty", got)
				}
			})
		}
	})
}
