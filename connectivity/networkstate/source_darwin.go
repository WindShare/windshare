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

	// BSD routing entries carry no numeric metric comparable to Linux/Windows.
	// Rank global default routes ahead of interface-scoped (RTF_IFSCOPE) defaults
	// so the OS-selected primary uplink leads while secondary routed interfaces
	// keep their public IPv6 eligibility.
	darwinRouteMetricGlobal uint32 = 0
	darwinRouteMetricScoped uint32 = 1

	darwinRouteDisallowedFlags = unix.RTF_BLACKHOLE |
		unix.RTF_REJECT |
		unix.RTF_HOST |
		unix.RTF_BROADCAST |
		unix.RTF_MULTICAST |
		unix.RTF_WASCLONED |
		unix.RTF_CONDEMNED |
		unix.RTF_DEAD
)

// RFC 4291 §2.6.1 link-local subnet-router anycast (zero interface ID). macOS
// installs synthetic IPv6 placeholder routes targeting fe80::%utunN (UGcIg) on
// idle system tunnels; it is never a unicast default router address.
var darwinLinkLocalAnycastGateway = netip.MustParseAddr("fe80::")

type darwinInterface struct {
	index int
	name  string
	flags net.Flags
	class string
}

type darwinRouteKey struct {
	family  int
	index   int
	gateway netip.Addr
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
	var routes []Route
	seen := make(map[darwinRouteKey]int)
	for _, message := range messages {
		rm, ok := message.(*route.RouteMessage)
		if !ok || rm.Err != nil {
			continue
		}
		if rm.Flags&unix.RTF_UP == 0 || rm.Flags&darwinRouteDisallowedFlags != 0 {
			continue
		}
		family, ok := darwinDefaultRouteFamily(rm.Addrs)
		if !ok {
			continue
		}
		index, rawGateway := darwinRouteTarget(rm, family)
		if index <= 0 {
			continue
		}
		iface, active := interfaces[index]
		if !active {
			continue
		}
		gateway, eligible := darwinNormalizeRouteGateway(rm.Flags, iface, rawGateway)
		if !eligible {
			continue
		}
		metric := darwinRouteMetricGlobal
		if rm.Flags&unix.RTF_IFSCOPE != 0 {
			metric = darwinRouteMetricScoped
		}
		key := darwinRouteKey{family: family, index: index, gateway: gateway}
		if pos, exists := seen[key]; exists {
			if metric < routes[pos].Metric {
				routes[pos].Metric = metric
			}
			continue
		}
		seen[key] = len(routes)
		routes = append(routes, Route{
			InterfaceIndex: index,
			Gateway:        gateway,
			Family:         family,
			Metric:         metric,
		})
	}
	return routes
}

// darwinNormalizeRouteGateway distinguishes genuine default egress routes from
// macOS synthetic placeholder routes (fe80::%utunN, UGcIg) and interface-scoped
// or broadcast-interface on-link cloning routes (e.g., default link#N UCSIg on
// bridge100 from container/VM hypervisors or Internet Sharing).
func darwinNormalizeRouteGateway(flags int, iface darwinInterface, gateway netip.Addr) (netip.Addr, bool) {
	if gateway.IsValid() && (gateway.IsLoopback() || gateway.IsMulticast()) {
		return netip.Addr{}, false
	}
	hasUnicastGateway := flags&unix.RTF_GATEWAY != 0 &&
		gateway.IsValid() &&
		gateway.WithZone("") != darwinLinkLocalAnycastGateway
	if hasUnicastGateway {
		return gateway, true
	}
	// Interface-routed /0 defaults without a unicast next hop (including global
	// utun routes carrying LinkAddr or the fe80:: zero-IID placeholder) are only
	// eligible as non-scoped global tunnel defaults.
	scoped := flags&unix.RTF_IFSCOPE != 0
	isTunnel := iface.flags&net.FlagPointToPoint != 0 || iface.class == ClassVPN
	if !scoped && isTunnel {
		return netip.Addr{}, true
	}
	return netip.Addr{}, false
}

func darwinDefaultRouteFamily(addrs []route.Addr) (int, bool) {
	if len(addrs) <= unix.RTAX_DST {
		return 0, false
	}
	var mask route.Addr
	if len(addrs) > unix.RTAX_NETMASK {
		mask = addrs[unix.RTAX_NETMASK]
	}
	switch dst := addrs[unix.RTAX_DST].(type) {
	case *route.Inet4Addr:
		if dst.IP != [4]byte{} {
			return 0, false
		}
		if mask == nil {
			return 4, true
		}
		mask4, ok := mask.(*route.Inet4Addr)
		return 4, ok && mask4.IP == [4]byte{}
	case *route.Inet6Addr:
		if dst.IP != [16]byte{} {
			return 0, false
		}
		if mask == nil {
			return 6, true
		}
		mask6, ok := mask.(*route.Inet6Addr)
		return 6, ok && mask6.IP == [16]byte{}
	default:
		return 0, false
	}
}

func darwinRouteTarget(rm *route.RouteMessage, family int) (int, netip.Addr) {
	index := rm.Index
	gateway, gwLinkIndex, gwZone := darwinRouteGateway(rm.Addrs, family)
	if index <= 0 {
		index = gwLinkIndex
	}
	if index <= 0 && len(rm.Addrs) > unix.RTAX_IFP {
		if ifp, ok := rm.Addrs[unix.RTAX_IFP].(*route.LinkAddr); ok && ifp.Index > 0 {
			index = ifp.Index
		}
	}
	if index <= 0 && gwZone > 0 {
		index = gwZone
	}
	if gateway.IsValid() && gateway.Is6() && gateway.IsLinkLocalUnicast() {
		zoneIndex := index
		if gwZone > 0 {
			zoneIndex = gwZone
		}
		gateway = darwinAddressZone(gateway, zoneIndex)
	}
	return index, gateway
}

func darwinRouteGateway(addrs []route.Addr, family int) (gateway netip.Addr, linkIndex, gwZone int) {
	if len(addrs) <= unix.RTAX_GATEWAY {
		return netip.Addr{}, 0, 0
	}
	switch gw := addrs[unix.RTAX_GATEWAY].(type) {
	case *route.Inet4Addr:
		if family == 4 {
			if ip := netip.AddrFrom4(gw.IP); !ip.IsUnspecified() {
				return ip, 0, 0
			}
		}
	case *route.Inet6Addr:
		if family == 6 {
			if ip := netip.AddrFrom16(gw.IP).Unmap(); !ip.IsUnspecified() {
				return ip, 0, gw.ZoneID
			}
		}
	case *route.LinkAddr:
		if gw.Index > 0 {
			return netip.Addr{}, gw.Index, 0
		}
	}
	return netip.Addr{}, 0, 0
}

func darwinAddressZone(ip netip.Addr, index int) netip.Addr {
	if ip.Is6() && ip.IsLinkLocalUnicast() && index > 0 {
		return ip.WithZone(strconv.Itoa(index))
	}
	return ip
}
