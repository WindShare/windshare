//go:build linux

package networkstate

import (
	"context"
	"encoding/binary"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// IFA_FLAGS carries the full flags word; if present it supersedes ifaddrmsg's byte.
	linuxAddressFlags = 8
	// Nested IFLA_LINKINFO attribute identifying the kernel link driver kind
	// (e.g., "bridge", "veth", "dummy", "wireguard", "tun").
	linuxInfoKindAttr        = 1
	linuxNetlinkAttrTypeMask = 0x3fff
	linuxNetlinkAttrAlign    = 4
	// Exclude cached/cloned entries and nexthops marked dead or without carrier.
	linuxRouteDisallowedFlags = unix.RTM_F_CLONED | unix.RTNH_F_DEAD | unix.RTNH_F_LINKDOWN
)

func (SystemSource) Snapshot(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		return State{}, err
	}
	linkMessages, err := linuxNetlinkMessages(syscall.RTM_GETLINK)
	if err != nil {
		return State{}, err
	}
	linkKinds, err := linuxLinkKinds(linkMessages)
	if err != nil {
		return State{}, err
	}
	now := time.Now()
	messages, err := linuxNetlinkMessages(syscall.RTM_GETADDR)
	if err != nil {
		return State{}, err
	}
	addresses, err := linuxAddresses(messages, interfaces, linkKinds, now)
	if err != nil {
		return State{}, err
	}
	messages, err = linuxNetlinkMessages(syscall.RTM_GETROUTE)
	if err != nil {
		return State{}, err
	}
	routes, err := linuxRoutes(messages, interfaces)
	if err != nil {
		return State{}, err
	}
	return State{Addresses: addresses, Routes: routes}, ctx.Err()
}

func linuxNetlinkMessages(kind int) ([]syscall.NetlinkMessage, error) {
	data, err := syscall.NetlinkRIB(kind, syscall.AF_UNSPEC)
	if err != nil {
		return nil, err
	}
	return syscall.ParseNetlinkMessage(data)
}

func linuxLinkKinds(messages []syscall.NetlinkMessage) (map[int]string, error) {
	kinds := make(map[int]string)
	for _, message := range messages {
		if message.Header.Type != syscall.RTM_NEWLINK || len(message.Data) < syscall.SizeofIfInfomsg {
			continue
		}
		index := int(int32(binary.NativeEndian.Uint32(message.Data[4:8])))
		if index <= 0 {
			continue
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(&message)
		if err != nil {
			return nil, err
		}
		if kind := linuxLinkInfoKind(attrs); kind != "" {
			kinds[index] = kind
		}
	}
	return kinds, nil
}

func linuxLinkInfoKind(attrs []syscall.NetlinkRouteAttr) string {
	for _, attr := range attrs {
		if attr.Attr.Type&linuxNetlinkAttrTypeMask != syscall.IFLA_LINKINFO {
			continue
		}
		if kind := parseLinuxLinkInfoKind(attr.Value); kind != "" {
			return kind
		}
	}
	return ""
}

func parseLinuxLinkInfoKind(payload []byte) string {
	for len(payload) >= syscall.SizeofRtAttr {
		rawLen := int(binary.NativeEndian.Uint16(payload[0:2]))
		attrType := binary.NativeEndian.Uint16(payload[2:4]) & linuxNetlinkAttrTypeMask
		if rawLen < syscall.SizeofRtAttr || rawLen > len(payload) {
			return ""
		}
		if attrType == linuxInfoKindAttr {
			return strings.TrimRight(string(payload[syscall.SizeofRtAttr:rawLen]), "\x00")
		}
		aligned := (rawLen + linuxNetlinkAttrAlign - 1) &^ (linuxNetlinkAttrAlign - 1)
		if aligned >= len(payload) {
			return ""
		}
		payload = payload[aligned:]
	}
	return ""
}

// linuxInterfaceClass separates host-local software switches/bridges (Docker,
// Podman, libvirt, Kubernetes CNI/IPVS) from physical NICs and overlay VPNs
// while keeping VLAN/bond/team interfaces in the physical/unknown class.
func linuxInterfaceClass(flags net.Flags, linkKind string) string {
	if interfaceClassFromFlags(flags) == ClassVPN {
		return ClassVPN
	}
	switch linkKind {
	case "wireguard", "tun":
		return ClassVPN
	case "bridge", "veth", "dummy", "openvswitch":
		return ClassVirtual
	default:
		return ClassUnknown
	}
}

func linuxAddresses(messages []syscall.NetlinkMessage, interfaces []net.Interface, linkKinds map[int]string, now time.Time) ([]Address, error) {
	byIndex := make(map[int]net.Interface, len(interfaces))
	for _, iface := range interfaces {
		byIndex[iface.Index] = iface
	}
	var addresses []Address
	for _, message := range messages {
		if message.Header.Type != syscall.RTM_NEWADDR || len(message.Data) < syscall.SizeofIfAddrmsg {
			continue
		}
		index := int(binary.NativeEndian.Uint32(message.Data[4:8]))
		iface, ok := byIndex[index]
		if !ok || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(&message)
		if err != nil {
			return nil, err
		}
		address := linuxAddress(iface, linkKinds[index], uint32(message.Data[2]), attrs, now)
		if address.IP.IsLoopback() {
			continue
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

func linuxAddress(iface net.Interface, linkKind string, flags uint32, attrs []syscall.NetlinkRouteAttr, now time.Time) Address {
	address := Address{InterfaceIndex: iface.Index, InterfaceName: iface.Name, Class: linuxInterfaceClass(iface.Flags, linkKind)}
	for _, attr := range attrs {
		switch attr.Attr.Type {
		case syscall.IFA_ADDRESS:
			if !address.IP.IsValid() {
				address.IP, _ = netip.AddrFromSlice(attr.Value)
			}
		case syscall.IFA_LOCAL:
			address.IP, _ = netip.AddrFromSlice(attr.Value)
		case syscall.IFA_CACHEINFO:
			if len(attr.Value) >= 8 {
				address.PreferredUntil = linuxLifetime(now, binary.NativeEndian.Uint32(attr.Value[:4]))
				address.ValidUntil = linuxLifetime(now, binary.NativeEndian.Uint32(attr.Value[4:8]))
			}
		case linuxAddressFlags:
			if len(attr.Value) >= 4 {
				flags = binary.NativeEndian.Uint32(attr.Value[:4])
			}
		}
	}
	address.Tentative = flags&(syscall.IFA_F_TENTATIVE|syscall.IFA_F_DADFAILED) != 0
	address.Deprecated = flags&syscall.IFA_F_DEPRECATED != 0
	address.IP = linuxAddressZone(address.IP.Unmap(), iface.Index)
	return address
}

func linuxRoutes(messages []syscall.NetlinkMessage, interfaces []net.Interface) ([]Route, error) {
	byIndex := make(map[int]net.Interface, len(interfaces))
	for _, iface := range interfaces {
		byIndex[iface.Index] = iface
	}
	var routes []Route
	for _, message := range messages {
		// RTM_GETROUTE dumps every kernel routing table. Keep only unicast
		// main-table default routes without TOS selectors or dead/linkdown/cloned flags.
		if message.Header.Type != syscall.RTM_NEWROUTE ||
			len(message.Data) < syscall.SizeofRtMsg ||
			message.Data[1] != 0 ||
			message.Data[3] != 0 ||
			message.Data[7] != syscall.RTN_UNICAST {
			continue
		}
		family := message.Data[0]
		if family != syscall.AF_INET && family != syscall.AF_INET6 {
			continue
		}
		flags := binary.NativeEndian.Uint32(message.Data[8:12])
		if flags&linuxRouteDisallowedFlags != 0 {
			continue
		}
		attrs, err := syscall.ParseNetlinkRouteAttr(&message)
		if err != nil {
			return nil, err
		}
		route, table := linuxRoute(family, uint32(message.Data[4]), attrs)
		if table != unix.RT_TABLE_MAIN {
			continue
		}
		// ECMP (RTA_MULTIPATH) and nexthop-group (RTA_NH_ID) routes omit top-level
		// RTA_OIF; drop routes without a valid active non-loopback egress interface.
		if route.InterfaceIndex <= 0 {
			continue
		}
		iface, ok := byIndex[route.InterfaceIndex]
		if !ok || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if route.Gateway.IsValid() && (route.Gateway.IsLoopback() || route.Gateway.IsMulticast()) {
			continue
		}
		routes = append(routes, route)
	}
	return routes, nil
}

func linuxRoute(family byte, table uint32, attrs []syscall.NetlinkRouteAttr) (Route, uint32) {
	route := Route{Family: 6}
	if family == syscall.AF_INET {
		route.Family = 4
	}
	for _, attr := range attrs {
		switch attr.Attr.Type {
		case syscall.RTA_GATEWAY:
			route.Gateway, _ = netip.AddrFromSlice(attr.Value)
		case syscall.RTA_OIF:
			if len(attr.Value) >= 4 {
				route.InterfaceIndex = int(binary.NativeEndian.Uint32(attr.Value[:4]))
			}
		case syscall.RTA_PRIORITY:
			if len(attr.Value) >= 4 {
				route.Metric = binary.NativeEndian.Uint32(attr.Value[:4])
			}
		case unix.RTA_TABLE:
			if len(attr.Value) >= 4 {
				table = binary.NativeEndian.Uint32(attr.Value[:4])
			}
		}
	}
	route.Gateway = linuxAddressZone(route.Gateway, route.InterfaceIndex)
	return route, table
}

func linuxAddressZone(ip netip.Addr, index int) netip.Addr {
	if ip.Is6() && ip.IsLinkLocalUnicast() {
		return ip.WithZone(strconv.Itoa(index))
	}
	return ip
}

func linuxLifetime(now time.Time, seconds uint32) time.Time {
	if seconds == ^uint32(0) {
		return time.Time{}
	}
	return now.Add(time.Duration(seconds) * time.Second)
}
