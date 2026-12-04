//go:build windows

package networkstate

import (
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
