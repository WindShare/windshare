//go:build darwin

package networkstate

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"runtime"
	"strconv"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

const (
	// Darwin netinet6/in6_var.h defines struct in6_ifreq as 16-byte ifr_name plus
	// a 272-byte union (largest member: struct icmp6_ifstat = 34 * uint64), giving
	// sizeof(struct in6_ifreq) == 288 (0x120) on 64-bit Darwin (amd64/arm64).
	darwinIn6IfreqSize        = 288
	darwinIn6IfreqPayloadSize = darwinIn6IfreqSize - unix.IFNAMSIZ
	darwinSockaddrIn6Size     = 28

	// _IOWR('i', 73, struct in6_ifreq) and _IOWR('i', 81, struct in6_ifreq) on
	// 64-bit Darwin; x/sys/unix does not export IPv6-specific netinet6 ioctls.
	darwinSIOCGIFAFLAGIN6     uint = 0xc1206949
	darwinSIOCGIFALIFETIMEIN6 uint = 0xc1206951

	// Darwin netinet6/in6_var.h IPv6 interface address state flags (IN6_IFF_*).
	darwinIn6IFFAnycast    uint32 = 0x0001
	darwinIn6IFFTentative  uint32 = 0x0002
	darwinIn6IFFDuplicated uint32 = 0x0004
	darwinIn6IFFDetached   uint32 = 0x0008
	darwinIn6IFFDeprecated uint32 = 0x0010

	// Darwin netinet6/nd6.h ND6_INFINITE_LIFETIME.
	darwinIn6InfiniteLifetime uint32 = ^uint32(0)

	// Darwin net/if.h IFRTYPE_FUNCTIONAL_* values returned by SIOCGIFFUNCTIONALTYPE.
	darwinFunctionalTypeUnknown       uint32 = 0
	darwinFunctionalTypeWired         uint32 = 2
	darwinFunctionalTypeWiFiInfra     uint32 = 3
	darwinFunctionalTypeWiFiAWDL      uint32 = 4
	darwinFunctionalTypeCellular      uint32 = 5
	darwinFunctionalTypeIntCoproc     uint32 = 6
	darwinFunctionalTypeCompanionLink uint32 = 7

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

// macOS installs interface-scoped IPv6 placeholder default routes pointing to
// the zero-IID link-local prefix (fe80::%utunN, UGcIg) on idle system utun
// interfaces. Exclude these synthetic placeholders so dormant utun churn does
// not perturb Snapshot.Routes or promote unrouted VPN overlays ahead of LANs.
var darwinLinkLocalPlaceholderGateway = netip.MustParseAddr("fe80::")

// darwinIfreq matches Darwin's 32-byte struct ifreq (net/if.h) for
// SIOCGIFFUNCTIONALTYPE.
type darwinIfreq struct {
	Name           [unix.IFNAMSIZ]byte
	FunctionalType uint32
	_              [12]byte
}

// darwinIn6Ifreq matches Darwin's 288-byte struct in6_ifreq (netinet6/in6_var.h)
// on 64-bit Darwin. The zero-sized uint64 field enforces 8-byte struct alignment
// matching C's union layout without adding tail padding.
type darwinIn6Ifreq struct {
	Name [unix.IFNAMSIZ]byte
	_    [0]uint64
	Data [darwinIn6IfreqPayloadSize]byte
}

type darwinInterface struct {
	index int
	name  string
	flags net.Flags
	class string
}

type darwinIPv6Meta struct {
	anycast        bool
	tentative      bool
	deprecated     bool
	preferredUntil time.Time
	validUntil     time.Time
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
	case darwinFunctionalTypeWiFiAWDL, darwinFunctionalTypeIntCoproc, darwinFunctionalTypeCompanionLink:
		return ClassVirtual
	default:
		// Cellular (IFT_CELLULAR / IFRTYPE_FUNCTIONAL_CELLULAR) and unknown
		// mediums stay outside "vpn" and "virtual" so routed uplinks stay primary.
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
			if !exists || meta.anycast {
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
		index, gateway := darwinRouteTarget(rm, family)
		if index <= 0 || isDarwinPlaceholderScopedRoute(rm.Flags, gateway) {
			continue
		}
		if interfaces != nil {
			if _, active := interfaces[index]; !active {
				continue
			}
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

func isDarwinPlaceholderScopedRoute(flags int, gateway netip.Addr) bool {
	return flags&unix.RTF_IFSCOPE != 0 &&
		gateway.IsValid() &&
		gateway.WithZone("") == darwinLinkLocalPlaceholderGateway
}

func prepareDarwinIn6Ifreq(ifName string, ip netip.Addr) darwinIn6Ifreq {
	var req darwinIn6Ifreq
	copy(req.Name[:unix.IFNAMSIZ-1], ifName)
	// Leave sin6_scope_id and bytes [2:4] of link-local sin6_addr zero so XNU's
	// in6_control resolves the interface scope directly from ifr_name.
	req.Data[0] = darwinSockaddrIn6Size
	req.Data[1] = unix.AF_INET6
	addr16 := ip.As16()
	copy(req.Data[8:24], addr16[:])
	return req
}

func parseDarwinIn6Flags(req *darwinIn6Ifreq) uint32 {
	return binary.NativeEndian.Uint32(req.Data[0:4])
}

func parseDarwinIn6Lifetime(req *darwinIn6Ifreq) (preferredUntil, validUntil time.Time) {
	expire := int64(binary.NativeEndian.Uint64(req.Data[0:8]))
	preferred := int64(binary.NativeEndian.Uint64(req.Data[8:16]))
	vltime := binary.NativeEndian.Uint32(req.Data[16:20])
	pltime := binary.NativeEndian.Uint32(req.Data[20:24])
	return darwinLifetime(preferred, pltime), darwinLifetime(expire, vltime)
}

func darwinLifetime(expire int64, lifetime uint32) time.Time {
	if lifetime == darwinIn6InfiniteLifetime || expire <= 0 {
		return time.Time{}
	}
	return time.Unix(expire, 0)
}

type darwinSocketProber struct {
	ifFD int
	v6FD int
}

func newDarwinSocketProber() *darwinSocketProber {
	if fd, err := openDarwinSocket(unix.AF_INET6); err == nil {
		return &darwinSocketProber{ifFD: fd, v6FD: fd}
	}
	if fd, err := openDarwinSocket(unix.AF_INET); err == nil {
		return &darwinSocketProber{ifFD: fd, v6FD: -1}
	}
	return &darwinSocketProber{ifFD: -1, v6FD: -1}
}

func openDarwinSocket(family int) (int, error) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(family, unix.SOCK_DGRAM, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	return fd, err
}

func (p *darwinSocketProber) Close() {
	if p == nil {
		return
	}
	if p.ifFD >= 0 {
		_ = unix.Close(p.ifFD)
	}
	if p.v6FD >= 0 && p.v6FD != p.ifFD {
		_ = unix.Close(p.v6FD)
	}
	p.ifFD = -1
	p.v6FD = -1
}

func (p *darwinSocketProber) functionalType(ifName string) (uint32, bool) {
	if p == nil || p.ifFD < 0 || ifName == "" {
		return darwinFunctionalTypeUnknown, false
	}
	var req darwinIfreq
	copy(req.Name[:unix.IFNAMSIZ-1], ifName)
	if err := darwinIoctl(p.ifFD, unix.SIOCGIFFUNCTIONALTYPE, unsafe.Pointer(&req)); err != nil {
		return darwinFunctionalTypeUnknown, false
	}
	return req.FunctionalType, true
}

func (p *darwinSocketProber) ipv6Meta(ifName string, ip netip.Addr) (darwinIPv6Meta, bool) {
	if p == nil || p.v6FD < 0 || ifName == "" || !ip.Is6() {
		return darwinIPv6Meta{}, true
	}
	var meta darwinIPv6Meta
	flagsReq := prepareDarwinIn6Ifreq(ifName, ip)
	if err := darwinIoctl(p.v6FD, darwinSIOCGIFAFLAGIN6, unsafe.Pointer(&flagsReq)); err != nil {
		if isDarwinVanishedAddrErr(err) {
			return darwinIPv6Meta{}, false
		}
	} else {
		flags := parseDarwinIn6Flags(&flagsReq)
		meta.anycast = flags&darwinIn6IFFAnycast != 0
		meta.tentative = flags&(darwinIn6IFFTentative|darwinIn6IFFDuplicated) != 0
		meta.deprecated = flags&(darwinIn6IFFDeprecated|darwinIn6IFFDetached) != 0
		if meta.anycast {
			return meta, true
		}
	}

	lifetimeReq := prepareDarwinIn6Ifreq(ifName, ip)
	if err := darwinIoctl(p.v6FD, darwinSIOCGIFALIFETIMEIN6, unsafe.Pointer(&lifetimeReq)); err != nil {
		if isDarwinVanishedAddrErr(err) {
			return darwinIPv6Meta{}, false
		}
		return meta, true
	}
	meta.preferredUntil, meta.validUntil = parseDarwinIn6Lifetime(&lifetimeReq)
	return meta, true
}

func isDarwinVanishedAddrErr(err error) bool {
	return errors.Is(err, unix.EADDRNOTAVAIL) || errors.Is(err, unix.ENXIO)
}

func darwinIoctl(fd int, req uint, arg unsafe.Pointer) error {
	_, _, errno := darwinLibSystemCall(ioctlAddress, uintptr(fd), uintptr(req), uintptr(arg))
	runtime.KeepAlive(arg)
	if errno != 0 {
		return errno
	}
	return nil
}

// x/sys/unix does not expose a generic pointer ioctl on Darwin (needed for
// SIOCGIFFUNCTIONALTYPE, SIOCGIFAFLAG_IN6, and SIOCGIFALIFETIME_IN6). Calling
// libSystem's ioctl through syscall.syscall preserves Darwin arm64 vararg ABI
// handling without requiring CGO.
//
//go:linkname darwinLibSystemCall syscall.syscall
//go:uintptrescapes
func darwinLibSystemCall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, errno syscall.Errno)

var ioctlAddress uintptr

//go:cgo_import_dynamic windshare_networkstate_ioctl ioctl "/usr/lib/libSystem.B.dylib"
