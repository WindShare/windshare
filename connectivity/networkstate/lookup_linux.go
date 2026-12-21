//go:build linux

package networkstate

import (
	"context"
	"encoding/binary"
	"net/netip"
	"syscall"

	"golang.org/x/sys/unix"
)

// Lookups are local kernel decisions, never packets. Documentation addresses
// provide unrelated destinations if the first one is covered by a LAN prefix.
// A more-specific match is never evidence for a default route.
var (
	linuxLookupIPv4 = [...]netip.Addr{netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("198.51.100.1")}
	linuxLookupIPv6 = [...]netip.Addr{netip.MustParseAddr("2001:db8::1"), netip.MustParseAddr("3fff::1")}
)

func linuxPolicyLookup(ctx context.Context) linuxRouteLookup {
	return func(source netip.Addr) (linuxDefaultRoute, bool) {
		targets := linuxLookupIPv6
		if source.Is4() {
			targets = linuxLookupIPv4
		}
		for _, target := range targets {
			if ctx.Err() != nil {
				break
			}
			if entry, ok := linuxFIBMatch(source, target); ok {
				return entry, true
			}
		}
		return linuxDefaultRoute{}, false
	}
}

// Give each request its own unicast socket. A rejected or unavailable policy
// lookup must not block polling or invalidate unrelated main-table routes.
func linuxFIBMatch(source, target netip.Addr) (linuxDefaultRoute, bool) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		return linuxDefaultRoute{}, false
	}
	defer func() { _ = unix.Close(fd) }()
	kernel := &unix.SockaddrNetlink{Family: unix.AF_NETLINK}
	request := linuxRouteRequest(source, target)
	if request == nil || unix.Sendto(fd, request, 0, kernel) != nil {
		return linuxDefaultRoute{}, false
	}
	// RTM_GETROUTE queues its single response during sendto. No subscription
	// or multipart dump shares this socket.
	const maxRouteReply = 8 << 10 // Linux NLMSG_GOODSIZE upper bound for a single FIB match.
	var buffer [maxRouteReply]byte
	n, from, err := unix.Recvfrom(fd, buffer[:], 0)
	sender, ok := from.(*unix.SockaddrNetlink)
	if err != nil || !ok || sender.Pid != 0 {
		return linuxDefaultRoute{}, false
	}
	replies, err := syscall.ParseNetlinkMessage(buffer[:n])
	if err != nil || len(replies) != 1 {
		return linuxDefaultRoute{}, false
	}
	entry, err := parseLinuxDefault(replies[0])
	return entry, err == nil && entry.InterfaceIndex > 0
}

func linuxRouteRequest(source, target netip.Addr) []byte {
	// Match a source-bound UDP socket without forcing an interface or table.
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
	data = appendLinuxRouteAttr(data, unix.RTA_IP_PROTO, []byte{unix.IPPROTO_UDP})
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
