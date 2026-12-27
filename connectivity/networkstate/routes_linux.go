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

type linuxRouteLookup func(source, target netip.Addr, protocol byte) (linuxDefaultRoute, error)

func linuxNetworkState(ctx context.Context, messages []syscall.NetlinkMessage, active map[int]net.Interface, addresses []Address, lookup linuxRouteLookup) (State, error) {
	state := State{Addresses: addresses}
	type egress struct {
		index int
		ipv4  bool
	}
	policies := make(map[egress][]linuxDefaultRoute)
	var main mainTable
	for _, message := range messages {
		entry, coverage, err := parseLinuxRoute(message)
		if err != nil {
			return State{}, err
		}
		if _, ok := active[entry.InterfaceIndex]; !ok {
			continue
		}
		if entry.table == unix.RT_TABLE_MAIN {
			main.add(entry.Route, coverage)
			continue
		}
		if coverage != defaultPrefix {
			continue
		}
		key := egress{entry.InterfaceIndex, entry.Family == 4}
		policies[key] = append(policies[key], entry)
	}
	// Pairing and source binding discard the original prefix competition.
	// Keep its result only when ordinary defaults cannot reproduce it.
	if len(main.lower) != 0 || len(main.upper) != 0 || len(policies) != 0 ||
		slices.ContainsFunc(main.defaults, func(r Route) bool { return r.Source.IsValid() }) {
		state.exits = main.exits(addresses)
	}
	state.Routes = main.candidateDefaults()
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
		for _, protocol := range [...]byte{unix.IPPROTO_UDP, unix.IPPROTO_TCP} {
			route, err := resolveLinuxPolicy(ctx, addr, candidates, protocol, lookup)
			if ctx.Err() != nil {
				return State{}, ctx.Err()
			}
			if err != nil {
				slog.DebugContext(ctx, "linux_policy_route_unconfirmed", "interface_index", addr.InterfaceIndex, "source_bits", addr.IP.BitLen(), "protocol", protocol, "error", err)
			} else if route.InterfaceIndex != 0 {
				state.Routes = append(state.Routes, route)
			}
		}
	}
	return state, nil
}

// The dump and the kernel's FIB match must satisfy the same eligibility rules.
// A zero result has no egress and cannot match an active interface.
func parseLinuxDefault(message syscall.NetlinkMessage) (linuxDefaultRoute, error) {
	entry, coverage, err := parseLinuxRoute(message)
	if err != nil || coverage != defaultPrefix {
		return linuxDefaultRoute{}, err
	}
	return entry, nil
}

func parseLinuxRoute(message syscall.NetlinkMessage) (linuxDefaultRoute, routeCoverage, error) {
	// Avoid decoding every prefix when a VPN or routing daemon installs a large FIB.
	const dstLenOffset = 1 // offsetof(struct rtmsg, rtm_dst_len)
	if message.Header.Type != unix.RTM_NEWROUTE || len(message.Data) < unix.SizeofRtMsg || message.Data[dstLenOffset] > 1 {
		return linuxDefaultRoute{}, 0, nil
	}
	var header unix.RtMsg
	if _, err := binary.Decode(message.Data, binary.NativeEndian, &header); err != nil {
		return linuxDefaultRoute{}, 0, err
	}
	// Source-specific IPv6 defaults can be the only route advertised by a home router.
	if header.Tos != 0 || header.Type != unix.RTN_UNICAST || header.Flags&linuxRouteDisallowedFlags != 0 {
		return linuxDefaultRoute{}, 0, nil
	}
	entry := linuxDefaultRoute{table: uint32(header.Table), Family: linuxIPFamily(uint16(header.Family))}
	if entry.Family == 0 {
		return linuxDefaultRoute{}, 0, nil
	}
	attrs, err := syscall.ParseNetlinkRouteAttr(&message)
	if err != nil {
		return linuxDefaultRoute{}, 0, err
	}
	coverage := entry.decodeAttributes(header, attrs)
	// Multipath routes without a top-level OIF have no single socket owner.
	if coverage == 0 || entry.InterfaceIndex <= 0 || entry.table == unix.RT_TABLE_UNSPEC {
		return linuxDefaultRoute{}, 0, nil
	}
	entry.Gateway = linuxAddressZone(entry.Gateway, entry.InterfaceIndex)
	return entry, coverage, nil
}

func linuxIPFamily(family uint16) int {
	switch family {
	case unix.AF_INET:
		return 4
	case unix.AF_INET6:
		return 6
	default:
		return 0
	}
}

func (e *linuxDefaultRoute) decodeAttributes(header unix.RtMsg, attrs []syscall.NetlinkRouteAttr) routeCoverage {
	var dst netip.Addr
	for _, attr := range attrs {
		kind := attr.Attr.Type & linuxNetlinkAttrTypeMask
		switch kind {
		case unix.RTA_SRC, unix.RTA_DST:
			if kind == unix.RTA_SRC && header.Src_len == 0 {
				continue
			}
			ip, ok := netip.AddrFromSlice(attr.Value)
			if !ok || ip.Is4() != (e.Family == 4) {
				return 0
			}
			if kind == unix.RTA_DST {
				dst = ip
			} else {
				e.Source = netip.PrefixFrom(ip, int(header.Src_len)).Masked()
			}
		default:
			if !e.applyAttribute(kind, attr.Value) {
				return 0
			}
		}
	}
	// A missing or malformed selector must never widen a scoped route.
	if header.Src_len > 0 && !e.Source.IsValid() {
		return 0
	}
	// Linux may omit RTA_DST only for a literal default.
	if header.Dst_len == 0 && !dst.IsValid() {
		return defaultPrefix
	}
	return defaultCoverage(dst, header.Dst_len)
}

func (e *linuxDefaultRoute) applyAttribute(kind uint16, value []byte) bool {
	switch kind {
	case unix.RTA_VIA, unix.RTA_GATEWAY:
		// rtvia carries the next hop's own family. An IPv4 default via
		// IPv6 still identifies the outbound link and its real next hop.
		family := e.Family
		if kind == unix.RTA_VIA {
			const familySize = 2 // struct rtvia.rtvia_family
			if len(value) < familySize {
				return false
			}
			family = linuxIPFamily(binary.NativeEndian.Uint16(value))
			value = value[familySize:]
		}
		gateway, ok := netip.AddrFromSlice(value)
		if !ok || e.Gateway.IsValid() || family == 0 || gateway.Is4() != (family == 4) || gateway.Is4In6() ||
			gateway.IsUnspecified() || gateway.IsLoopback() || gateway.IsMulticast() {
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
