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

func windowsRow(index uint32, destination, gateway string, metric uint32) windowsForwardRow {
	prefix := netip.MustParsePrefix(destination)
	row := windowsForwardRow{
		InterfaceIndex: index, Destination: prefix.Addr(), PrefixLength: uint8(prefix.Bits()),
		Metric: metric, ValidLifetime: 3600,
	}
	if gateway != "" {
		row.NextHop = netip.MustParseAddr(gateway)
	}
	return row
}

func windowsTable(rows []windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) mainTable {
	var table mainTable
	for _, row := range rows {
		table.addWindowsRoute(row, metrics)
	}
	return table
}

func collectWindowsDefaultRoutes(rows []windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) []Route {
	return windowsTable(rows, metrics).candidateDefaults()
}

func TestWindowsSplitDefaultRoutes(t *testing.T) {
	t.Run("dual stack on-link VPN alongside Wi-Fi", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{5, 4}: 35, {7, 4}: 5, {7, 6}: 10}
		rows := []windowsForwardRow{
			windowsRow(5, "0.0.0.0/0", "192.168.1.1", 10),
			windowsRow(7, "0.0.0.0/1", "", 0),
			windowsRow(7, "128.0.0.0/1", "0.0.0.0", 0),
			windowsRow(7, "::/1", "::", 2),
			windowsRow(7, "8000::/1", "", 2),
		}
		table := windowsTable(rows, metrics)
		observe := func(v6 string) State {
			return table.windowsState([]Address{
				address("192.168.1.50", 5), address("10.8.0.2", 7), address(v6, 7),
			}, func(routeLink) bool { return false })
		}
		var observer Observer
		now := time.Unix(1_700_000_000, 0)
		first, _ := observer.Observe(observe("2001:db8:2::2"), now)
		want := []Route{
			{InterfaceIndex: 7, Family: 4, Metric: 5, destinationBits: 1},
			{InterfaceIndex: 5, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: 45},
			{InterfaceIndex: 7, Family: 6, Metric: 12, destinationBits: 1},
		}
		if got := first.Routes(); !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		if !slices.ContainsFunc(first.State().egressView().Addresses, func(a Address) bool {
			return a.IP == netip.MustParseAddr("2001:db8:2::2")
		}) {
			t.Fatal("VPN global IPv6 absent from egress view")
		}
		next, changed := observer.Observe(observe("2001:db8:2::3"), now.Add(time.Second))
		if !changed || next.EgressGenerationID() == first.EgressGenerationID() {
			t.Fatal("rotating a routed VPN IPv6 address must refresh egress")
		}
	})

	t.Run("best cost per half, scoped gateway and saturated interface cost", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{7, 4}: 5, {9, 6}: 50}
		rows := []windowsForwardRow{
			windowsRow(7, "0.0.0.0/1", "10.8.0.1", 30),
			windowsRow(7, "0.0.0.0/1", "10.8.0.1", 10),
			windowsRow(7, "128.0.0.0/1", "10.8.0.1", 40),
			windowsRow(7, "128.0.0.0/1", "10.8.0.1", 20),
			windowsRow(7, "128.0.0.0/1", "10.8.0.1", 50),
			windowsRow(9, "::/1", "fe80::1", 10),
			windowsRow(9, "8000::/1", "fe80::1", math.MaxUint32-5),
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		slices.SortFunc(got, compareRoutes)
		want := []Route{
			{InterfaceIndex: 7, Gateway: netip.MustParseAddr("10.8.0.1"), Family: 4, Metric: 25, destinationBits: 1},
			{InterfaceIndex: 9, Gateway: netip.MustParseAddr("fe80::1%9"), Family: 6, Metric: math.MaxUint32, destinationBits: 1},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("a pair supersedes a cheaper default on its own link", func(t *testing.T) {
		metrics := map[windowsAdapterMetricKey]uint32{{7, 4}: 5}
		rows := []windowsForwardRow{
			windowsRow(7, "0.0.0.0/0", "10.8.0.1", 1),
			windowsRow(7, "0.0.0.0/1", "10.8.0.1", 10),
			windowsRow(7, "128.0.0.0/1", "10.8.0.1", 20),
		}
		got := collectWindowsDefaultRoutes(rows, metrics)
		want := []Route{{InterfaceIndex: 7, Gateway: netip.MustParseAddr("10.8.0.1"), Family: 4, Metric: 25, destinationBits: 1}}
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
