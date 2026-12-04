//go:build !windows && !linux && !darwin

package networkstate

import (
	"context"
	"net"
	"net/netip"
)

// Unsupported platform route/lifetime metadata remains unknown rather than
// inventing public-IPv6 suitability from interface enumeration alone; only
// OS-reported point-to-point flags are used to classify tunnel/VPN interfaces.
func (SystemSource) Snapshot(ctx context.Context) (State, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return State{}, err
	}
	state := State{}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := iface.Addrs()
		if err != nil {
			return State{}, err
		}
		class := interfaceClassFromFlags(iface.Flags)
		for _, address := range addresses {
			prefix, err := netip.ParsePrefix(address.String())
			if err != nil {
				continue
			}
			ip := prefix.Addr().Unmap()
			if ip.IsLoopback() {
				continue
			}
			state.Addresses = append(state.Addresses, Address{IP: ip, InterfaceIndex: iface.Index, InterfaceName: iface.Name, Class: class})
		}
	}
	return state, ctx.Err()
}
