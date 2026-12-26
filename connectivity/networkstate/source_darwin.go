//go:build darwin

package networkstate

import (
	"context"
	"net"
	"net/netip"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

const (
	// Darwin net/if.h IFRTYPE_FUNCTIONAL_* values returned by SIOCGIFFUNCTIONALTYPE.
	darwinFunctionalTypeUnknown       uint32 = 0
	darwinFunctionalTypeWired         uint32 = 2
	darwinFunctionalTypeWiFiInfra     uint32 = 3
	darwinFunctionalTypeWiFiAWDL      uint32 = 4
	darwinFunctionalTypeCellular      uint32 = 5
	darwinFunctionalTypeIntCoproc     uint32 = 6
	darwinFunctionalTypeCompanionLink uint32 = 7
	darwinFunctionalTypeManagement    uint32 = 8
)

func (SystemSource) Snapshot(ctx context.Context) (State, error) {
	if err := ctx.Err(); err != nil {
		return State{}, err
	}
	ifRIB, err := route.FetchRIB(unix.AF_UNSPEC, route.RIBTypeInterface, 0)
	if err != nil {
		return State{}, err
	}
	ifMessages, err := route.ParseRIB(route.RIBTypeInterface, ifRIB)
	if err != nil {
		return State{}, err
	}
	routeRIB, err := route.FetchRIB(unix.AF_UNSPEC, route.RIBTypeRoute, 0)
	if err != nil {
		return State{}, err
	}
	routeMessages, err := route.ParseRIB(route.RIBTypeRoute, routeRIB)
	if err != nil {
		return State{}, err
	}

	prober := newDarwinSocketProber()
	defer prober.Close()

	interfaces := darwinInterfaces(ifMessages, prober.functionalType)
	addresses := darwinAddresses(ifMessages, interfaces, prober.ipv6Meta)
	routes := darwinRoutes(routeMessages, interfaces)
	return State{Addresses: addresses, Routes: routes}, ctx.Err()
}

func darwinInterfaces(
	messages []route.Message,
	probeFunctionalType func(ifName string) (uint32, bool),
) map[int]darwinInterface {
	interfaces := make(map[int]darwinInterface)
	for _, message := range messages {
		ifm, ok := message.(*route.InterfaceMessage)
		if !ok || ifm.Index <= 0 {
			continue
		}
		flags := darwinLinkFlags(ifm.Flags)
		if flags&net.FlagUp == 0 || flags&net.FlagLoopback != 0 {
			continue
		}
		ifType := darwinInterfaceType(ifm)
		var functionalType uint32
		if probeFunctionalType != nil && ifm.Name != "" && darwinNeedsFunctionalTypeProbe(flags, ifType) {
			if probed, ok := probeFunctionalType(ifm.Name); ok {
				functionalType = probed
			}
		}
		interfaces[ifm.Index] = darwinInterface{
			index: ifm.Index,
			name:  ifm.Name,
			flags: flags,
			class: darwinInterfaceClass(flags, ifType, functionalType),
		}
	}
	return interfaces
}

func darwinLinkFlags(rawFlags int) net.Flags {
	var flags net.Flags
	if rawFlags&unix.IFF_UP != 0 {
		flags |= net.FlagUp
	}
	if rawFlags&unix.IFF_RUNNING != 0 {
		flags |= net.FlagRunning
	}
	if rawFlags&unix.IFF_BROADCAST != 0 {
		flags |= net.FlagBroadcast
	}
	if rawFlags&unix.IFF_LOOPBACK != 0 {
		flags |= net.FlagLoopback
	}
	if rawFlags&unix.IFF_POINTOPOINT != 0 {
		flags |= net.FlagPointToPoint
	}
	if rawFlags&unix.IFF_MULTICAST != 0 {
		flags |= net.FlagMulticast
	}
	return flags
}

func darwinInterfaceType(ifm *route.InterfaceMessage) int {
	for _, sys := range ifm.Sys() {
		if metrics, ok := sys.(*route.InterfaceMetrics); ok {
			return metrics.Type
		}
	}
	return 0
}

// darwinNeedsFunctionalTypeProbe skips SIOCGIFFUNCTIONALTYPE when link flags or
// IFT_* already classify the interface. XNU evaluates SIOCGIFFUNCTIONALTYPE with
// exclude_delegate=FALSE, so delegated VPN tunnels can report their underlying
// Wi-Fi/wired medium and must be classified as VPN before consulting it.
func darwinNeedsFunctionalTypeProbe(flags net.Flags, ifType int) bool {
	if interfaceClassFromFlags(flags) == ClassVPN {
		return false
	}
	switch ifType {
	case unix.IFT_PPP, unix.IFT_GIF, unix.IFT_STF, unix.IFT_ENC, unix.IFT_PROPVIRTUAL,
		unix.IFT_BRIDGE, unix.IFT_FAITH, unix.IFT_PFLOG, unix.IFT_PFSYNC, unix.IFT_PKTAP:
		return false
	default:
		return true
	}
}

func darwinInterfaceClass(flags net.Flags, ifType int, functionalType uint32) string {
	if interfaceClassFromFlags(flags) == ClassVPN {
		return ClassVPN
	}
	switch ifType {
	case unix.IFT_PPP, unix.IFT_GIF, unix.IFT_STF, unix.IFT_ENC, unix.IFT_PROPVIRTUAL:
		return ClassVPN
	case unix.IFT_BRIDGE, unix.IFT_FAITH, unix.IFT_PFLOG, unix.IFT_PFSYNC, unix.IFT_PKTAP:
		return ClassVirtual
	}
	switch functionalType {
	case darwinFunctionalTypeWired:
		return ClassEthernet
	case darwinFunctionalTypeWiFiInfra:
		return ClassWiFi
	case darwinFunctionalTypeWiFiAWDL, darwinFunctionalTypeIntCoproc,
		darwinFunctionalTypeCompanionLink, darwinFunctionalTypeManagement:
		return ClassVirtual
	case darwinFunctionalTypeCellular:
		// Cellular uplinks stay outside "vpn" and "virtual" so routed WWAN
		// uplinks remain in the primary non-VPN routed tier.
		return ClassUnknown
	default:
		return ClassUnknown
	}
}

func darwinAddresses(
	messages []route.Message,
	interfaces map[int]darwinInterface,
	probeIPv6 func(ifName string, ip netip.Addr) (darwinIPv6Meta, bool),
) []Address {
	var addresses []Address
	for _, message := range messages {
		ifam, ok := message.(*route.InterfaceAddrMessage)
		if !ok || len(ifam.Addrs) <= unix.RTAX_IFA {
			continue
		}
		iface, ok := interfaces[ifam.Index]
		if !ok {
			continue
		}
		ip, ok := darwinAddrIP(ifam.Addrs[unix.RTAX_IFA])
		if !ok || ip.IsLoopback() {
			continue
		}
		addr := Address{
			IP:             darwinAddressZone(ip, iface.index),
			InterfaceIndex: iface.index,
			InterfaceName:  iface.name,
			Class:          iface.class,
		}
		if ip.Is6() && probeIPv6 != nil && iface.name != "" {
			meta, exists := probeIPv6(iface.name, ip)
			if !exists || meta.anycast || meta.clat46 {
				continue
			}
			addr.Tentative = meta.tentative
			addr.Deprecated = meta.deprecated
			addr.PreferredUntil = meta.preferredUntil
			addr.ValidUntil = meta.validUntil
		}
		addresses = append(addresses, addr)
	}
	return addresses
}

func darwinAddrIP(raw route.Addr) (netip.Addr, bool) {
	switch addr := raw.(type) {
	case *route.Inet4Addr:
		return netip.AddrFrom4(addr.IP), true
	case *route.Inet6Addr:
		return netip.AddrFrom16(addr.IP).Unmap(), true
	default:
		return netip.Addr{}, false
	}
}

func darwinRoutes(messages []route.Message, interfaces map[int]darwinInterface) []Route {
	rows := make([]darwinRouteRow, 0, len(messages))
	for _, message := range messages {
		rm, ok := message.(*route.RouteMessage)
		if !ok {
			continue
		}
		rows = append(rows, decodeDarwinRouteRow(rm))
	}
	return darwinDefaultRoutes(rows, interfaces)
}

func decodeDarwinRouteRow(rm *route.RouteMessage) darwinRouteRow {
	row := darwinRouteRow{Index: rm.Index, Flags: rm.Flags, Failed: rm.Err != nil}
	if len(rm.Addrs) > unix.RTAX_DST && rm.Addrs[unix.RTAX_DST] != nil {
		if dst, ok := darwinAddrIP(rm.Addrs[unix.RTAX_DST]); ok {
			row.HasDst, row.Dst = true, dst
		}
	}
	if len(rm.Addrs) > unix.RTAX_NETMASK && rm.Addrs[unix.RTAX_NETMASK] != nil {
		row.HasMask = true
		if mask, ok := darwinAddrIP(rm.Addrs[unix.RTAX_NETMASK]); ok {
			row.MaskValid, row.Mask = true, mask
		}
	}
	if len(rm.Addrs) > unix.RTAX_GATEWAY && rm.Addrs[unix.RTAX_GATEWAY] != nil {
		switch gw := rm.Addrs[unix.RTAX_GATEWAY].(type) {
		case *route.Inet4Addr:
			row.GatewayKind, row.Gateway = darwinGatewayInet, netip.AddrFrom4(gw.IP)
		case *route.Inet6Addr:
			row.GatewayKind, row.Gateway, row.GatewayZone = darwinGatewayInet, netip.AddrFrom16(gw.IP), gw.ZoneID
		case *route.LinkAddr:
			row.GatewayKind, row.GatewayLinkIndex = darwinGatewayLink, gw.Index
		default:
			row.GatewayKind = darwinGatewayOther
		}
	}
	if len(rm.Addrs) > unix.RTAX_IFP {
		if ifp, ok := rm.Addrs[unix.RTAX_IFP].(*route.LinkAddr); ok {
			row.IFPIndex = ifp.Index
		}
	}
	return row
}
