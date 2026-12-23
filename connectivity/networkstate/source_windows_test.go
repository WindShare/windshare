//go:build windows

package networkstate

import (
	"net/netip"
	"testing"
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
		got, ok := windowsDefaultRoute(decoded, map[windowsAdapterMetricKey]uint32{{index: 7, family: 4}: 5})
		if !ok || got.Family != 4 || got.Gateway.IsValid() || got.Metric != 15 {
			t.Fatalf("unexpected route: %+v (ok=%v)", got, ok)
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
		got, ok := windowsDefaultRoute(decoded, map[windowsAdapterMetricKey]uint32{{index: 5, family: 4}: 30})
		if !ok || got.Family != 4 || got.Gateway != netip.MustParseAddr("192.168.1.1") || got.Metric != 40 {
			t.Fatalf("unexpected route: %+v (ok=%v)", got, ok)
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
		got, ok := windowsDefaultRoute(decoded, map[windowsAdapterMetricKey]uint32{{index: 9, family: 6}: 30})
		if !ok || got.Family != 6 || got.Gateway != netip.MustParseAddr("fe80::1%9") || got.Metric != 286 {
			t.Fatalf("unexpected route: %+v (ok=%v)", got, ok)
		}
	})
}
