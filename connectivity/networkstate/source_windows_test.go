//go:build windows

package networkstate

import (
	"maps"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	// IANA/NDIS cellular interface types stay outside "vpn" so routed WWAN
	// uplinks remain in the physical-or-unknown routed tier.
	ifTypeWWANPP  uint32 = 243
	ifTypeWWANPP2 uint32 = 244
)

func TestAdapterClass(t *testing.T) {
	tests := []struct {
		name     string
		kind     uint32
		hardware bool
		want     string
	}{
		{name: "wifi-hardware", kind: windows.IF_TYPE_IEEE80211, hardware: true, want: ClassWiFi},
		{name: "wifi-direct-hotspot", kind: windows.IF_TYPE_IEEE80211, hardware: false, want: ClassWiFi},
		{name: "ethernet-physical", kind: windows.IF_TYPE_ETHERNET_CSMACD, hardware: true, want: ClassEthernet},
		{name: "ethernet-virtual-switch", kind: windows.IF_TYPE_ETHERNET_CSMACD, hardware: false, want: ClassVirtual},
		{name: "tunnel", kind: windows.IF_TYPE_TUNNEL, hardware: false, want: ClassVPN},
		{name: "ppp", kind: windows.IF_TYPE_PPP, hardware: false, want: ClassVPN},
		{name: "prop-virtual-wintun", kind: ifTypePropVirtual, hardware: false, want: ClassVPN},
		{name: "wwan-gsm-cellular", kind: ifTypeWWANPP, hardware: true, want: ClassUnknown},
		{name: "wwan-cdma-cellular", kind: ifTypeWWANPP2, hardware: true, want: ClassUnknown},
		{name: "other-hardware", kind: windows.IF_TYPE_OTHER, hardware: true, want: ClassUnknown},
		{name: "other-virtual", kind: windows.IF_TYPE_OTHER, hardware: false, want: ClassVirtual},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := adapterClass(tc.kind, tc.hardware); got != tc.want {
				t.Fatalf("adapterClass(%d, %v) = %q, want %q", tc.kind, tc.hardware, got, tc.want)
			}
		})
	}
}

func TestAdapterNeedsHardwareProbe(t *testing.T) {
	if adapterNeedsHardwareProbe(windows.IF_TYPE_IEEE80211) {
		t.Fatal("wifi should not need hardware probe")
	}
	if adapterNeedsHardwareProbe(ifTypePropVirtual) || adapterNeedsHardwareProbe(windows.IF_TYPE_TUNNEL) || adapterNeedsHardwareProbe(windows.IF_TYPE_PPP) {
		t.Fatal("vpn types should not need hardware probe")
	}
	if !adapterNeedsHardwareProbe(windows.IF_TYPE_ETHERNET_CSMACD) || !adapterNeedsHardwareProbe(windows.IF_TYPE_OTHER) {
		t.Fatal("ethernet and other adapters should probe hardware status")
	}
	if !adapterIsHardware(0, 0) {
		t.Fatal("zero LUID/index must fail open as hardware")
	}
}

func TestMIBIfRow2Layout(t *testing.T) {
	var row mibIfRow2
	if got := unsafe.Sizeof(row); got != 1352 {
		t.Fatalf("sizeof(mibIfRow2) = %d, want 1352", got)
	}
	if got := unsafe.Offsetof(row.InterfaceIndex); got != 8 {
		t.Fatalf("offsetof(InterfaceIndex) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(row.Type); got != 1128 {
		t.Fatalf("offsetof(Type) = %d, want 1128", got)
	}
	if got := unsafe.Offsetof(row.InterfaceAndOperStatusFlags); got != 1152 {
		t.Fatalf("offsetof(InterfaceAndOperStatusFlags) = %d, want 1152", got)
	}
	if got := unsafe.Offsetof(row.OperStatus); got != 1156 {
		t.Fatalf("offsetof(OperStatus) = %d, want 1156", got)
	}
	if got := unsafe.Offsetof(row.TransmitLinkSpeed); got != 1192 {
		t.Fatalf("offsetof(TransmitLinkSpeed) = %d, want 1192", got)
	}
}

func TestDecodeWindowsForwardRow(t *testing.T) {
	t.Run("on-link IPv4 default with AF_UNSPEC next hop", func(t *testing.T) {
		var row windows.MibIpForwardRow2
		row.InterfaceIndex = 7
		row.DestinationPrefix.Prefix.Family = windows.AF_INET
		row.DestinationPrefix.PrefixLength = 0
		row.NextHop.Family = windows.AF_UNSPEC
		row.ValidLifetime = 3600
		row.Metric = 10

		decoded := decodeWindowsForwardRow(&row)
		if decoded.InterfaceIndex != 7 || decoded.Destination != netip.MustParseAddr("0.0.0.0") || decoded.NextHop.IsValid() {
			t.Fatalf("unexpected decoded row: %+v", decoded)
		}
		got := collectWindowsDefaultRoutes([]windowsForwardRow{decoded}, map[windowsAdapterMetricKey]uint32{{index: 7, family: 4}: 5})
		want := []Route{{InterfaceIndex: 7, Family: 4, Metric: 15}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("IPv4 default with unicast gateway", func(t *testing.T) {
		var row windows.MibIpForwardRow2
		row.InterfaceIndex = 5
		row.DestinationPrefix.Prefix.Family = windows.AF_INET
		row.NextHop.Family = windows.AF_INET
		(*windows.RawSockaddrInet4)(unsafe.Pointer(&row.NextHop)).Addr = [4]byte{192, 168, 1, 1}
		row.ValidLifetime = 3600
		row.Metric = 10

		decoded := decodeWindowsForwardRow(&row)
		if decoded.Destination != netip.MustParseAddr("0.0.0.0") || decoded.NextHop != netip.MustParseAddr("192.168.1.1") {
			t.Fatalf("unexpected decoded row: %+v", decoded)
		}
		got := collectWindowsDefaultRoutes([]windowsForwardRow{decoded}, map[windowsAdapterMetricKey]uint32{{index: 5, family: 4}: 30})
		want := []Route{{InterfaceIndex: 5, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: 40}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("IPv6 default with link-local gateway", func(t *testing.T) {
		var row windows.MibIpForwardRow2
		row.InterfaceIndex = 9
		row.DestinationPrefix.Prefix.Family = windows.AF_INET6
		row.NextHop.Family = windows.AF_INET6
		(*windows.RawSockaddrInet6)(unsafe.Pointer(&row.NextHop)).Addr = netip.MustParseAddr("fe80::1").As16()
		row.ValidLifetime = 3600
		row.Metric = 256

		decoded := decodeWindowsForwardRow(&row)
		if decoded.Destination != netip.MustParseAddr("::") || decoded.NextHop != netip.MustParseAddr("fe80::1") {
			t.Fatalf("unexpected decoded row: %+v", decoded)
		}
		got := collectWindowsDefaultRoutes([]windowsForwardRow{decoded}, map[windowsAdapterMetricKey]uint32{{index: 9, family: 6}: 30})
		want := []Route{{InterfaceIndex: 9, Gateway: netip.MustParseAddr("fe80::1%9"), Family: 6, Metric: 286}}
		if !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("complementary IPv4 /1 split-default rows", func(t *testing.T) {
		var lower, upper windows.MibIpForwardRow2
		lower.InterfaceIndex = 7
		lower.DestinationPrefix.Prefix.Family = windows.AF_INET
		lower.DestinationPrefix.PrefixLength = 1
		lower.NextHop.Family = windows.AF_UNSPEC
		lower.ValidLifetime = 3600

		upper.InterfaceIndex = 7
		upper.DestinationPrefix.Prefix.Family = windows.AF_INET
		upper.DestinationPrefix.PrefixLength = 1
		(*windows.RawSockaddrInet4)(unsafe.Pointer(&upper.DestinationPrefix.Prefix)).Addr = [4]byte{128, 0, 0, 0}
		upper.NextHop.Family = windows.AF_INET
		upper.ValidLifetime = 3600

		metrics := map[windowsAdapterMetricKey]uint32{{index: 7, family: 4}: 5}
		table := decodeWindowsRoutes([]windows.MibIpForwardRow2{lower, upper}, metrics)
		want := []Route{{InterfaceIndex: 7, Family: 4, Metric: 5, destinationBits: 1}}
		if got := table.candidateDefaults(); !slices.Equal(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}

func testWindowsSocketAddress(ip netip.Addr) windows.SocketAddress {
	var raw syscall.RawSockaddrAny
	if ip.Is4() {
		sa4 := (*syscall.RawSockaddrInet4)(unsafe.Pointer(&raw))
		sa4.Family = syscall.AF_INET
		sa4.Addr = ip.As4()
		return windows.SocketAddress{Sockaddr: &raw, SockaddrLength: int32(unsafe.Sizeof(*sa4))}
	}
	sa6 := (*syscall.RawSockaddrInet6)(unsafe.Pointer(&raw))
	sa6.Family = syscall.AF_INET6
	sa6.Addr = ip.As16()
	return windows.SocketAddress{Sockaddr: &raw, SockaddrLength: int32(unsafe.Sizeof(*sa6))}
}

func testWindowsUnicast(ip netip.Addr, next *windows.IpAdapterUnicastAddress) *windows.IpAdapterUnicastAddress {
	return &windows.IpAdapterUnicastAddress{
		Next:              next,
		Address:           testWindowsSocketAddress(ip),
		DadState:          windows.IpDadStatePreferred,
		PreferredLifetime: ^uint32(0),
		ValidLifetime:     ^uint32(0),
	}
}

func TestCollectWindowsAdapters(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	vpnName := windows.StringToUTF16Ptr("WireGuard")
	vpnID, err := windows.BytePtrFromString("{vpn-guid}")
	if err != nil {
		t.Fatal(err)
	}
	wifiName := windows.StringToUTF16Ptr("Wi-Fi")
	wifiID, err := windows.BytePtrFromString("{wifi-guid}")
	if err != nil {
		t.Fatal(err)
	}

	wifiAddress := testWindowsUnicast(netip.MustParseAddr("2001:db8::9"), nil)
	wifiAddress.OnLinkPrefixLength = 64
	wifiOnlyV6 := &windows.IpAdapterAddresses{
		OperStatus:   windows.IfOperStatusUp,
		IfType:       windows.IF_TYPE_IEEE80211,
		IfIndex:      0,
		Ipv6IfIndex:  9,
		Ipv4Metric:   99,
		Ipv6Metric:   30,
		FriendlyName: wifiName,
		AdapterName:  wifiID,
		FirstUnicastAddress: testWindowsUnicast(netip.MustParseAddr("::1"),
			testWindowsUnicast(netip.MustParseAddr("fe80::2"), wifiAddress)),
	}
	vpnOnlyV4 := &windows.IpAdapterAddresses{
		Next:                wifiOnlyV6,
		OperStatus:          windows.IfOperStatusUp,
		IfType:              ifTypePropVirtual,
		IfIndex:             7,
		Ipv6IfIndex:         0,
		Ipv4Metric:          0,
		Ipv6Metric:          99,
		FriendlyName:        vpnName,
		AdapterName:         vpnID,
		FirstUnicastAddress: testWindowsUnicast(netip.MustParseAddr("10.8.0.2"), nil),
	}
	loopback := &windows.IpAdapterAddresses{
		Next:                vpnOnlyV4,
		OperStatus:          windows.IfOperStatusUp,
		IfType:              windows.IF_TYPE_SOFTWARE_LOOPBACK,
		IfIndex:             1,
		Ipv6IfIndex:         1,
		Ipv4Metric:          75,
		Ipv6Metric:          75,
		FirstUnicastAddress: testWindowsUnicast(netip.MustParseAddr("127.0.0.1"), nil),
	}
	disconnected := &windows.IpAdapterAddresses{
		Next:                loopback,
		OperStatus:          windows.IfOperStatusDown,
		IfType:              windows.IF_TYPE_IEEE80211,
		IfIndex:             2,
		Ipv6IfIndex:         2,
		Ipv4Metric:          10,
		Ipv6Metric:          10,
		FirstUnicastAddress: testWindowsUnicast(netip.MustParseAddr("192.168.1.50"), nil),
	}

	addresses, metrics := collectWindowsAdapters(disconnected, now)
	wantMetrics := map[windowsAdapterMetricKey]uint32{
		{index: 7, family: 4}: 0,
		{index: 9, family: 6}: 30,
	}
	if !maps.Equal(metrics, wantMetrics) {
		t.Fatalf("metrics = %+v, want %+v", metrics, wantMetrics)
	}
	wantAddresses := []Address{
		{
			IP:             netip.MustParseAddr("10.8.0.2"),
			InterfaceIndex: 7,
			InterfaceName:  "WireGuard",
			AdapterID:      "{vpn-guid}",
			Class:          ClassVPN,
		},
		{
			IP:             netip.MustParseAddr("fe80::2%9"),
			InterfaceIndex: 9,
			InterfaceName:  "Wi-Fi",
			AdapterID:      "{wifi-guid}",
			Class:          ClassWiFi,
		},
		{
			IP:             netip.MustParseAddr("2001:db8::9"),
			OnLinkPrefix:   netip.MustParsePrefix("2001:db8::/64"),
			InterfaceIndex: 9,
			InterfaceName:  "Wi-Fi",
			AdapterID:      "{wifi-guid}",
			Class:          ClassWiFi,
		},
	}
	if !slices.Equal(addresses, wantAddresses) {
		t.Fatalf("addresses = %+v, want %+v", addresses, wantAddresses)
	}
}
