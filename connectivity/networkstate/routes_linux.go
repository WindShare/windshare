//go:build linux

package networkstate

import (
	"context"
	"encoding/binary"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

const linuxRouteDisallowedFlags = unix.RTM_F_CLONED | unix.RTNH_F_DEAD | unix.RTNH_F_LINKDOWN

type linuxDefaultRoute struct {
	Route
	table uint32
}

type linuxRouteLookup func(source, target netip.Addr) (linuxDefaultRoute, error)

func linuxNetworkState(ctx context.Context, messages []syscall.NetlinkMessage, active map[int]net.Interface, addresses []Address, lookup linuxRouteLookup) (State, error) {
	state := State{Addresses: addresses}
	type egress struct {
		index int
		ipv4  bool
	}
	policies := make(map[egress][]linuxDefaultRoute)
	for _, message := range messages {
		entry, err := parseLinuxDefault(message)
		if err != nil {
			return State{}, err
		}
		if _, ok := active[entry.InterfaceIndex]; !ok {
			continue
		}
		if entry.table == unix.RT_TABLE_MAIN {
			state.Routes = append(state.Routes, entry.Route)
			continue
		}
		key := egress{entry.InterfaceIndex, entry.Family == 4}
		policies[key] = append(policies[key], entry)
	}
	if len(policies) == 0 {
		return state, ctx.Err()
	}

	for _, addr := range addresses {
		candidates := policies[egress{addr.InterfaceIndex, addr.IP.Is4()}]
		if !addr.IP.IsGlobalUnicast() || addr.Tentative || addr.Deprecated || !slices.ContainsFunc(candidates, func(r linuxDefaultRoute) bool {
			return r.AppliesTo(addr.InterfaceIndex, addr.IP)
		}) {
			continue
		}
		route, err := resolveLinuxPolicy(ctx, addr, candidates, lookup)
		if ctx.Err() != nil {
			return State{}, ctx.Err()
		}
		if err != nil {
			slog.DebugContext(ctx, "linux_policy_route_unconfirmed", "interface_index", addr.InterfaceIndex, "source_bits", addr.IP.BitLen(), "error", err)
			if addr.IP.Is6() && !addr.IP.IsPrivate() {
				if state.unconfirmedIPv6 == nil {
					state.unconfirmedIPv6 = make(map[localAddress]struct{})
				}
				state.unconfirmedIPv6[localAddress{addr.InterfaceIndex, addr.IP}] = struct{}{}
			}
		} else if route.InterfaceIndex != 0 {
			state.Routes = append(state.Routes, route)
		}
	}
	return state, nil
}

// The dump and the kernel's FIB match must satisfy the same eligibility rules.
// A zero result has no egress and cannot match an active interface.
func parseLinuxDefault(message syscall.NetlinkMessage) (linuxDefaultRoute, error) {
	// Avoid decoding every prefix when a VPN or routing daemon installs a large FIB.
	const dstLenOffset = 1 // offsetof(struct rtmsg, rtm_dst_len)
	if message.Header.Type != unix.RTM_NEWROUTE || len(message.Data) < unix.SizeofRtMsg || message.Data[dstLenOffset] != 0 {
		return linuxDefaultRoute{}, nil
	}
	var header unix.RtMsg
	if _, err := binary.Decode(message.Data, binary.NativeEndian, &header); err != nil {
		return linuxDefaultRoute{}, err
	}
	// Source-specific IPv6 defaults can be the only route advertised by a home router.
	if header.Tos != 0 || header.Type != unix.RTN_UNICAST || header.Flags&linuxRouteDisallowedFlags != 0 {
		return linuxDefaultRoute{}, nil
	}
	entry := linuxDefaultRoute{table: uint32(header.Table)}
	switch header.Family {
	case unix.AF_INET:
		entry.Family = 4
	case unix.AF_INET6:
		entry.Family = 6
	default:
		return linuxDefaultRoute{}, nil
	}
	attrs, err := syscall.ParseNetlinkRouteAttr(&message)
	if err != nil {
		return linuxDefaultRoute{}, err
	}
	for _, attr := range attrs {
		kind := attr.Attr.Type & linuxNetlinkAttrTypeMask
		if kind == unix.RTA_SRC && header.Src_len > 0 {
			ip, ok := netip.AddrFromSlice(attr.Value)
			if !ok || ip.Is4() != (entry.Family == 4) {
				return linuxDefaultRoute{}, nil
			}
			entry.Source = netip.PrefixFrom(ip, int(header.Src_len)).Masked()
		}
		if !entry.applyAttribute(kind, attr.Value) {
			return linuxDefaultRoute{}, nil
		}
	}
	// A missing or malformed selector must never widen a scoped route.
	if header.Src_len > 0 && !entry.Source.IsValid() {
		return linuxDefaultRoute{}, nil
	}
	// Multipath routes without a top-level OIF have no single socket owner.
	if entry.InterfaceIndex <= 0 || entry.table == unix.RT_TABLE_UNSPEC {
		return linuxDefaultRoute{}, nil
	}
	entry.Gateway = linuxAddressZone(entry.Gateway, entry.InterfaceIndex)
	return entry, nil
}

func (e *linuxDefaultRoute) applyAttribute(kind uint16, value []byte) bool {
	switch kind {
	case unix.RTA_GATEWAY:
		gateway, ok := netip.AddrFromSlice(value)
		if !ok || gateway.IsLoopback() || gateway.IsMulticast() {
			return false
		}
		e.Gateway = gateway
	case unix.RTA_OIF, unix.RTA_PRIORITY, unix.RTA_TABLE:
		if len(value) != 4 {
			return false
		}
		n := binary.NativeEndian.Uint32(value)
		switch kind {
		case unix.RTA_OIF:
			e.InterfaceIndex = int(n)
		case unix.RTA_PRIORITY:
			e.Metric = n
		case unix.RTA_TABLE:
			// Extended table IDs do not fit in the one-byte rtm_table field.
			e.table = n
		}
	}
	return true
}
