//go:build darwin

package networkstate

import (
	"context"
	"net"
	"net/netip"
	"strconv"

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

type darwinInterface struct {
	index int
	name  string
	flags net.Flags
	class string
}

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
		ip = ip.Unmap()
		if !ok || ip.IsLoopback() {
			continue
		}
		addr := Address{
			IP:             darwinAddressZone(ip, iface.index),
			InterfaceIndex: iface.index,
			InterfaceName:  iface.name,
			Class:          iface.class,
		}
		if mask, ok := darwinAddrIP(ifam.Addrs[unix.RTAX_NETMASK]); ok && iface.flags&net.FlagPointToPoint == 0 {
			if bits, size := net.IPMask(mask.AsSlice()).Size(); size == ip.BitLen() {
				addr.OnLinkPrefix = onLinkPrefix(ip, uint8(bits))
			}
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
		return netip.AddrFrom16(addr.IP), true
	default:
		return netip.Addr{}, false
	}
}

const darwinRouteDisallowedFlags = unix.RTF_BLACKHOLE | unix.RTF_REJECT | unix.RTF_HOST |
	unix.RTF_BROADCAST | unix.RTF_MULTICAST | unix.RTF_WASCLONED | unix.RTF_CONDEMNED | unix.RTF_DEAD

func darwinRoutes(messages []route.Message, interfaces map[int]darwinInterface) []Route {
	var routes darwinRouteCollector
	for _, message := range messages {
		rm, ok := message.(*route.RouteMessage)
		if !ok || rm.Err != nil || rm.Flags&unix.RTF_UP == 0 || rm.Flags&darwinRouteDisallowedFlags != 0 {
			continue
		}
		dst, ok := darwinAddrIP(darwinRouteAddr(rm, unix.RTAX_DST))
		if !ok {
			continue
		}
		var mask netip.Addr
		if raw := darwinRouteAddr(rm, unix.RTAX_NETMASK); raw != nil {
			if mask, ok = darwinAddrIP(raw); !ok {
				continue
			}
		}
		prefix := darwinRoutePrefix(dst, mask)
		if prefix == 0 {
			continue
		}
		index, gateway := darwinRouteTarget(rm, dst)
		iface, active := interfaces[index]
		if index <= 0 || !active {
			continue
		}
		scoped := rm.Flags&unix.RTF_IFSCOPE != 0
		// On-link defaults on broadcast interfaces are commonly cloning
		// routes from VM bridges. Only a global tunnel can omit its next hop.
		tunnel := iface.flags&net.FlagPointToPoint != 0 || iface.class == ClassVPN
		gateway, eligible := darwinNormalizeRouteGateway(gateway, rm.Flags&unix.RTF_GATEWAY != 0, !scoped && tunnel)
		if !eligible {
			continue
		}
		family := 6
		if dst.Is4() {
			family = 4
		}
		routes.add(darwinRouteKey{family: family, index: index, gateway: gateway}, scoped, prefix)
	}
	return routes.defaults()
}

func darwinRouteAddr(rm *route.RouteMessage, slot int) route.Addr {
	if slot >= len(rm.Addrs) {
		return nil
	}
	return rm.Addrs[slot]
}

func darwinRouteTarget(rm *route.RouteMessage, dst netip.Addr) (int, netip.Addr) {
	index := rm.Index
	raw := darwinRouteAddr(rm, unix.RTAX_GATEWAY)
	gateway, _ := darwinAddrIP(raw)
	if gateway.BitLen() != dst.BitLen() || gateway.Is4In6() {
		gateway = netip.Addr{}
	}
	if link, ok := raw.(*route.LinkAddr); ok && index <= 0 {
		index = link.Index
	}
	if ifp, ok := darwinRouteAddr(rm, unix.RTAX_IFP).(*route.LinkAddr); ok && index <= 0 {
		index = ifp.Index
	}
	zone := index
	if gw, ok := raw.(*route.Inet6Addr); ok && gateway.Is6() && !gateway.IsUnspecified() && gw.ZoneID > 0 {
		zone = gw.ZoneID
		if index <= 0 {
			index = zone
		}
	}
	return index, darwinAddressZone(gateway, zone)
}

func darwinAddressZone(ip netip.Addr, index int) netip.Addr {
	if ip.Is6() && ip.IsLinkLocalUnicast() && index > 0 {
		return ip.WithZone(strconv.Itoa(index))
	}
	return ip
}
