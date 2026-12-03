//go:build !windows

package networkstate

import (
	"net"
	"testing"
)

func TestInterfaceClassFromFlags(t *testing.T) {
	tests := []struct {
		name  string
		flags net.Flags
		want  string
	}{
		{
			name:  "point-to-point tunnel",
			flags: net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast,
			want:  "vpn",
		},
		{
			name:  "broadcast ethernet or wifi",
			flags: net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast,
			want:  "unknown",
		},
		{
			name:  "no flags",
			flags: 0,
			want:  "unknown",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := interfaceClassFromFlags(tc.flags); got != tc.want {
				t.Fatalf("interfaceClassFromFlags(%v) = %q, want %q", tc.flags, got, tc.want)
			}
		})
	}
}
