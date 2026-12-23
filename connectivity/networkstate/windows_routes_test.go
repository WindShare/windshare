package networkstate

import (
	"math"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func collectWindowsDefaultRoutes(rows []windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) []Route {
	var routes []Route
	for _, row := range rows {
		if route, ok := windowsDefaultRoute(row, metrics); ok {
			routes = append(routes, route)
		}
	}
	return routes
}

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
