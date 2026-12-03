//go:build windows

package networkstate

import (
	"testing"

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
		name string
		kind uint32
		want string
	}{
		{name: "wifi", kind: windows.IF_TYPE_IEEE80211, want: "wifi"},
		{name: "ethernet", kind: windows.IF_TYPE_ETHERNET_CSMACD, want: "ethernet"},
		{name: "tunnel", kind: windows.IF_TYPE_TUNNEL, want: "vpn"},
		{name: "ppp", kind: windows.IF_TYPE_PPP, want: "vpn"},
		{name: "prop-virtual-wintun", kind: ifTypePropVirtual, want: "vpn"},
		{name: "wwan-gsm-cellular", kind: ifTypeWWANPP, want: "unknown"},
		{name: "wwan-cdma-cellular", kind: ifTypeWWANPP2, want: "unknown"},
		{name: "other", kind: windows.IF_TYPE_OTHER, want: "unknown"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := adapterClass(tc.kind); got != tc.want {
				t.Fatalf("adapterClass(%d) = %q, want %q", tc.kind, got, tc.want)
			}
		})
	}
}
