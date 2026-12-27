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

type linuxCoverage uint8

const (
	linuxDefault linuxCoverage = 1 << iota
	linuxLowerHalf
	linuxUpperHalf
	linuxSplit = linuxLowerHalf | linuxUpperHalf
)

var (
	linuxIPv4UpperHalf = netip.MustParseAddr("128.0.0.0")
	linuxIPv6UpperHalf = netip.MustParseAddr("8000::")
)

type linuxDefaultRoute struct {
	Route
	table uint32
}

type linuxSplitKey struct {
	family         int
	interfaceIndex int
	gateway        netip.Addr
	source         netip.Prefix
}

type linuxSplitEntry struct {
	coverage    linuxCoverage
	lowerMetric uint32
	upperMetric uint32
}

// OpenVPN (redirect-gateway def1) and TUN-based VPN clients commonly override
// the main table's /0 default with complementary /1 halves (0.0.0.0/1 +
// 128.0.0.0/1, ::/1 + 8000::/1) without deleting the physical default route.
type linuxSplitCollector struct {
	order   []linuxSplitKey
	entries map[linuxSplitKey]linuxSplitEntry
}

func (c *linuxSplitCollector) add(route Route, coverage linuxCoverage) {
	if c.entries == nil {
		c.entries = make(map[linuxSplitKey]linuxSplitEntry)
	}
	key := linuxSplitKey{
		family:         route.Family,
		interfaceIndex: route.InterfaceIndex,
		gateway:        route.Gateway,
		source:         route.Source,
	}
	entry, seen := c.entries[key]
	if !seen {
		c.order = append(c.order, key)
	}
	if coverage == linuxLowerHalf && (entry.coverage&linuxLowerHalf == 0 || route.Metric < entry.lowerMetric) {
		entry.lowerMetric = route.Metric
	}
	if coverage == linuxUpperHalf && (entry.coverage&linuxUpperHalf == 0 || route.Metric < entry.upperMetric) {
		entry.upperMetric = route.Metric
	}
	entry.coverage |= coverage
	c.entries[key] = entry
}

func (c *linuxSplitCollector) defaults() []Route {
	if len(c.order) == 0 {
		return nil
	}
	routes := make([]Route, 0, len(c.order))
	for _, key := range c.order {
		entry := c.entries[key]
		if entry.coverage != linuxSplit {
			continue
		}
		routes = append(routes, Route{
			Source:         key.source,
			Origin:         RouteMain,
			InterfaceIndex: key.interfaceIndex,
			Gateway:        key.gateway,
			Family:         key.family,
			Metric:         max(entry.lowerMetric, entry.upperMetric),
		})
	}
	return routes
}

type linuxRouteLookup func(source, target netip.Addr, protocol byte) (linuxDefaultRoute, error)

func linuxNetworkState(ctx context.Context, messages []syscall.NetlinkMessage, active map[int]net.Interface, addresses []Address, lookup linuxRouteLookup) (State, error) {
	state := State{Addresses: addresses}
	type egress struct {
		index int
		ipv4  bool
	}
	policies := make(map[egress][]linuxDefaultRoute)
	var splits linuxSplitCollector
	for _, message := range messages {
		entry, coverage, err := parseLinuxRoute(message)
		if err != nil {
			return State{}, err
		}
		if _, ok := active[entry.InterfaceIndex]; !ok {
			continue
		}
		if entry.table == unix.RT_TABLE_MAIN {
			if coverage == linuxDefault {
				state.Routes = append(state.Routes, entry.Route)
			} else {
				splits.add(entry.Route, coverage)
			}
			continue
		}
		if coverage != linuxDefault {
			continue
		}
		key := egress{entry.InterfaceIndex, entry.Family == 4}
		policies[key] = append(policies[key], entry)
	}
	state.Routes = append(state.Routes, splits.defaults()...)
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
	if err != nil || coverage != linuxDefault {
		return linuxDefaultRoute{}, err
	}
	return entry, nil
}

func parseLinuxRoute(message syscall.NetlinkMessage) (linuxDefaultRoute, linuxCoverage, error) {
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
	entry := linuxDefaultRoute{table: uint32(header.Table)}
	switch header.Family {
	case unix.AF_INET:
		entry.Family = 4
	case unix.AF_INET6:
		entry.Family = 6
	default:
		return linuxDefaultRoute{}, 0, nil
	}
	attrs, err := syscall.ParseNetlinkRouteAttr(&message)
	if err != nil {
		return linuxDefaultRoute{}, 0, err
	}
	var dst netip.Addr
	var hasDst bool
	for _, attr := range attrs {
		kind := attr.Attr.Type & linuxNetlinkAttrTypeMask
		switch kind {
		case unix.RTA_DST:
			ip, ok := netip.AddrFromSlice(attr.Value)
			if !ok || ip.Is4() != (entry.Family == 4) {
				return linuxDefaultRoute{}, 0, nil
			}
			dst, hasDst = ip, true
		case unix.RTA_SRC:
			if header.Src_len > 0 {
				ip, ok := netip.AddrFromSlice(attr.Value)
				if !ok || ip.Is4() != (entry.Family == 4) {
					return linuxDefaultRoute{}, 0, nil
				}
				entry.Source = netip.PrefixFrom(ip, int(header.Src_len)).Masked()
			}
		default:
			if !entry.applyAttribute(kind, attr.Value) {
				return linuxDefaultRoute{}, 0, nil
			}
		}
	}
	coverage := linuxRouteCoverage(header.Dst_len, entry.Family, dst, hasDst)
	if coverage == 0 {
		return linuxDefaultRoute{}, 0, nil
	}
	// A missing or malformed selector must never widen a scoped route.
	if header.Src_len > 0 && !entry.Source.IsValid() {
		return linuxDefaultRoute{}, 0, nil
	}
	// Multipath routes without a top-level OIF have no single socket owner.
	if entry.InterfaceIndex <= 0 || entry.table == unix.RT_TABLE_UNSPEC {
		return linuxDefaultRoute{}, 0, nil
	}
	entry.Gateway = linuxAddressZone(entry.Gateway, entry.InterfaceIndex)
	return entry, coverage, nil
}

func linuxRouteCoverage(dstLen uint8, family int, dst netip.Addr, hasDst bool) linuxCoverage {
	switch dstLen {
	case 0:
		if hasDst && !dst.IsUnspecified() {
			return 0
		}
		return linuxDefault
	case 1:
		if !hasDst {
			return 0
		}
		if dst.IsUnspecified() {
			return linuxLowerHalf
		}
		if (family == 4 && dst == linuxIPv4UpperHalf) || (family == 6 && dst == linuxIPv6UpperHalf) {
			return linuxUpperHalf
		}
		return 0
	default:
		return 0
	}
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
