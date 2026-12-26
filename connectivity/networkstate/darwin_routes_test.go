package networkstate

import (
	"net"
	"net/netip"
	"slices"
	"testing"
)

func darwinTestInterfaces() map[int]darwinInterface {
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	ptp := net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast
	return map[int]darwinInterface{
		4:  {index: 4, name: "en0", flags: broadcast, class: ClassWiFi},
		5:  {index: 5, name: "en5", flags: broadcast, class: ClassEthernet},
		14: {index: 14, name: "utun4", flags: ptp, class: ClassVPN},
	}
}

func darwinV4Row(index, flags int, dst, mask, gw [4]byte) darwinRouteRow {
	return darwinRouteRow{
		Index: index, Flags: flags, HasDst: true, Dst: netip.AddrFrom4(dst),
		HasMask: true, MaskValid: true, Mask: netip.AddrFrom4(mask),
		GatewayKind: darwinGatewayInet, Gateway: netip.AddrFrom4(gw),
	}
}

func darwinV4LinkRow(index, flags int, dst, mask [4]byte, link int) darwinRouteRow {
	return darwinRouteRow{
		Index: index, Flags: flags, HasDst: true, Dst: netip.AddrFrom4(dst),
		HasMask: true, MaskValid: true, Mask: netip.AddrFrom4(mask),
		GatewayKind: darwinGatewayLink, GatewayLinkIndex: link,
	}
}

func darwinV6LinkRow(index, flags int, dst, mask [16]byte, link int) darwinRouteRow {
	return darwinRouteRow{
		Index: index, Flags: flags, HasDst: true, Dst: netip.AddrFrom16(dst),
		HasMask: true, MaskValid: true, Mask: netip.AddrFrom16(mask),
		GatewayKind: darwinGatewayLink, GatewayLinkIndex: link,
	}
}

var (
	darwinZero4  = [4]byte{}
	darwinHalf4  = [4]byte{0x80}
	darwinUpper4 = [4]byte{0x80}
	darwinZero16 = [16]byte{}
	darwinHalf16 = [16]byte{0x80}
)

func TestDarwinSplitDefaultRoutes(t *testing.T) {
	ifaces := darwinTestInterfaces()
	wifiGW := [4]byte{192, 168, 1, 1}
	up := darwinRTFUp
	gw := darwinRTFGateway

	cases := []struct {
		name string
		rows []darwinRouteRow
		want []Route
	}{
		{
			// wg-quick on macOS installs 0/1 and 128/1 on utun instead of a /0.
			name: "wireguard ipv4 split default overrides wifi default",
			rows: []darwinRouteRow{
				darwinV4Row(4, up|gw, darwinZero4, darwinZero4, wifiGW),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinZero4, darwinHalf4, 14),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinUpper4, darwinHalf4, 14),
			},
			want: []Route{
				{InterfaceIndex: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: darwinRouteMetricScoped},
				{InterfaceIndex: 14, Family: 4, Metric: darwinRouteMetricGlobal},
			},
		},
		{
			name: "wireguard ipv6 split default overrides wifi default",
			rows: []darwinRouteRow{
				{
					Index: 4, Flags: up | gw, HasDst: true, Dst: netip.IPv6Unspecified(),
					HasMask: true, MaskValid: true, Mask: netip.IPv6Unspecified(),
					GatewayKind: darwinGatewayInet, Gateway: netip.MustParseAddr("fe80::1"),
				},
				darwinV6LinkRow(14, up|darwinRTFStatic, darwinZero16, darwinHalf16, 14),
				darwinV6LinkRow(14, up|darwinRTFStatic, darwinHalf16, darwinHalf16, 14),
			},
			want: []Route{
				{InterfaceIndex: 4, Gateway: netip.MustParseAddr("fe80::1%4"), Family: 6, Metric: darwinRouteMetricScoped},
				{InterfaceIndex: 14, Family: 6, Metric: darwinRouteMetricGlobal},
			},
		},
		{
			name: "single lower half is not a default",
			rows: []darwinRouteRow{
				darwinV4Row(4, up|gw, darwinZero4, darwinZero4, wifiGW),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinZero4, darwinHalf4, 14),
			},
			want: []Route{
				{InterfaceIndex: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: darwinRouteMetricGlobal},
			},
		},
		{
			name: "halves on different interfaces are not a default",
			rows: []darwinRouteRow{
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinZero4, darwinHalf4, 14),
				darwinV4LinkRow(5, up|darwinRTFStatic, darwinUpper4, darwinHalf4, 5),
			},
			want: nil,
		},
		{
			name: "halves with different gateways are not a default",
			rows: []darwinRouteRow{
				darwinV4Row(14, up|gw, darwinZero4, darwinHalf4, [4]byte{10, 8, 0, 1}),
				darwinV4Row(14, up|gw, darwinUpper4, darwinHalf4, [4]byte{10, 8, 0, 2}),
			},
			want: nil,
		},
		{
			name: "scoped halves do not demote the global default",
			rows: []darwinRouteRow{
				darwinV4Row(4, up|gw, darwinZero4, darwinZero4, wifiGW),
				darwinV4Row(5, up|gw|darwinRTFIfScope, darwinZero4, darwinHalf4, [4]byte{10, 0, 0, 1}),
				darwinV4Row(5, up|gw|darwinRTFIfScope, darwinUpper4, darwinHalf4, [4]byte{10, 0, 0, 1}),
			},
			want: []Route{
				{InterfaceIndex: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: darwinRouteMetricGlobal},
				{InterfaceIndex: 5, Gateway: netip.MustParseAddr("10.0.0.1"), Family: 4, Metric: darwinRouteMetricScoped},
			},
		},
		{
			name: "split default on the same interface keeps its global default",
			rows: []darwinRouteRow{
				darwinV4LinkRow(14, up, darwinZero4, darwinZero4, 14),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinZero4, darwinHalf4, 14),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinUpper4, darwinHalf4, 14),
			},
			want: []Route{
				{InterfaceIndex: 14, Family: 4, Metric: darwinRouteMetricGlobal},
			},
		},
		{
			name: "rejected or down halves do not form a split default",
			rows: []darwinRouteRow{
				darwinV4Row(4, up|gw, darwinZero4, darwinZero4, wifiGW),
				darwinV4LinkRow(14, up|darwinRTFStatic, darwinZero4, darwinHalf4, 14),
				darwinV4LinkRow(14, darwinRTFStatic, darwinUpper4, darwinHalf4, 14),
			},
			want: []Route{
				{InterfaceIndex: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: darwinRouteMetricGlobal},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := darwinDefaultRoutes(tc.rows, ifaces)
			slices.SortFunc(got, func(a, b Route) int { return a.InterfaceIndex - b.InterfaceIndex })
			for _, route := range got {
				t.Logf("route iface=%d family=%d metric=%d gateway=%v", route.InterfaceIndex, route.Family, route.Metric, route.Gateway)
			}
			if len(got) == 0 {
				t.Logf("no default routes")
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("darwinDefaultRoutes = %+v, want %+v", got, tc.want)
			}
		})
	}
}

const darwinRTFStatic = 0x800
