//go:build linux

package networkstate

import (
	"context"
	"encoding/binary"
	"errors"
	"net/netip"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// Both destinations are local kernel queries, never packets. A single
// target may have its own rule or a more specific route.
var (
	linuxLookupIPv4 = [...]netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.1")}
	linuxLookupIPv6 = [...]netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("3fff::1")}
)

// A destination-specific rule can redirect even a default-prefix match.
// Consistent samples give us a useful policy egress for this transport.
// Disagreement leaves the source eligible for host ICE without promoting
// the sampled gateway or invalidating an independent main-table route.
func resolveLinuxPolicy(ctx context.Context, addr Address, candidates []linuxDefaultRoute, protocol byte, lookup linuxRouteLookup) (Route, error) {
	targets := linuxLookupIPv6
	if addr.IP.Is4() {
		targets = linuxLookupIPv4
	}
	var match linuxDefaultRoute
	for i, target := range targets {
		if err := ctx.Err(); err != nil {
			return Route{}, err
		}
		entry, err := lookup(addr.IP, target, protocol)
		if err != nil {
			return Route{}, err
		}
		if !entry.AppliesTo(addr.InterfaceIndex, addr.IP) || !slices.Contains(candidates, entry) {
			return Route{}, nil
		}
		if i > 0 && entry != match {
			return Route{}, nil
		}
		match = entry
	}
	match.Source = netip.PrefixFrom(addr.IP, addr.IP.BitLen())
	match.Origin = RoutePolicyUDP
	if protocol == unix.IPPROTO_TCP {
		match.Origin = RoutePolicyTCP
	}
	return match.Route, nil
}

var errLinuxRouteReply = errors.New("invalid route lookup response")
var errLinuxNotDefault = errors.New("lookup did not resolve to a usable default")

// Give each request its own unicast socket. A rejected or unavailable policy
// lookup must not block polling or invalidate unrelated main-table routes.
func linuxFIBMatch(source, target netip.Addr, protocol byte) (linuxDefaultRoute, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		return linuxDefaultRoute{}, err
	}
	defer func() { _ = unix.Close(fd) }()
	kernel := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	request := linuxRouteRequest(source, target, protocol)
	if request == nil {
		return linuxDefaultRoute{}, unix.EINVAL
	}
	if err := unix.Sendto(fd, request, 0, kernel); err != nil {
		return linuxDefaultRoute{}, err
	}
	// RTM_GETROUTE queues its single response during sendto. No subscription
	// or multipart dump shares this socket.
	const maxRouteReply = 8 << 10 // Linux NLMSG_GOODSIZE upper bound for a single FIB match.
	var buffer [maxRouteReply]byte
	n, from, err := unix.Recvfrom(fd, buffer[:], 0)
	if err != nil {
		return linuxDefaultRoute{}, err
	}
	if sender, ok := from.(*unix.SockaddrNetlink); !ok || sender.Pid != 0 {
		return linuxDefaultRoute{}, errLinuxRouteReply
	}
	return linuxFIBReply(buffer[:n])
}

func linuxFIBReply(data []byte) (linuxDefaultRoute, error) {
	replies, err := syscall.ParseNetlinkMessage(data)
	if err != nil || len(replies) != 1 {
		return linuxDefaultRoute{}, errLinuxRouteReply
	}
	reply := replies[0]
	if reply.Header.Type == unix.NLMSG_ERROR {
		if len(reply.Data) < 4 {
			return linuxDefaultRoute{}, errLinuxRouteReply
		}
		errno := syscall.Errno(-int32(binary.NativeEndian.Uint32(reply.Data)))
		// This result only describes the sampled destination.
		if errno == unix.ENETUNREACH {
			return linuxDefaultRoute{}, nil
		}
		return linuxDefaultRoute{}, errno
	}
	entry, err := parseLinuxDefault(reply)
	if err == nil && entry.InterfaceIndex == 0 {
		err = errLinuxNotDefault
	}
	return entry, err
}

func linuxRouteRequest(source, target netip.Addr, protocol byte) []byte {
	// Match a source-bound socket without forcing an interface or table.
	// FIB_MATCH reports the actual prefix instead of a cloned host route.
	header := unix.RtMsg{Family: unix.AF_INET6, Src_len: uint8(source.BitLen()), Dst_len: uint8(target.BitLen()), Flags: unix.RTM_F_FIB_MATCH}
	if source.Is4() {
		header.Family = unix.AF_INET
		// IPv4 otherwise reports the main table even on a policy lookup.
		header.Flags |= unix.RTM_F_LOOKUP_TABLE
	}
	data := make([]byte, unix.NLMSG_HDRLEN+unix.SizeofRtMsg)
	if _, err := binary.Encode(data[unix.NLMSG_HDRLEN:], binary.NativeEndian, header); err != nil {
		return nil
	}
	data = appendLinuxRouteAttr(data, unix.RTA_SRC, source.AsSlice())
	data = appendLinuxRouteAttr(data, unix.RTA_DST, target.AsSlice())
	data = appendLinuxRouteAttr(data, unix.RTA_IP_PROTO, []byte{protocol})
	message := unix.NlMsghdr{Len: uint32(len(data)), Type: unix.RTM_GETROUTE, Flags: unix.NLM_F_REQUEST}
	if _, err := binary.Encode(data, binary.NativeEndian, message); err != nil {
		return nil
	}
	return data
}

func appendLinuxRouteAttr(data []byte, kind uint16, value []byte) []byte {
	n := unix.SizeofRtAttr + len(value)
	data = binary.NativeEndian.AppendUint16(data, uint16(n))
	data = binary.NativeEndian.AppendUint16(data, kind)
	data = append(data, value...)
	return append(data, make([]byte, -n&(linuxNetlinkAttrAlign-1))...)
}
