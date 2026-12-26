package networkstate

// Intentionally compiled without a darwin build constraint (and without the
// *_darwin.go filename suffix) so pure macOS route-selection rules run under
// cross-platform go test -race on non-Darwin hosts as well.

import (
	"net"
	"net/netip"
	"strconv"
)

// Darwin net/route.h route flags (x/sys/unix only exports them on Darwin).
const (
	darwinRTFUp         = 0x1
	darwinRTFGateway    = 0x2
	darwinRTFHost       = 0x4
	darwinRTFReject     = 0x8
	darwinRTFBlackhole  = 0x1000
	darwinRTFWasCloned  = 0x20000
	darwinRTFBroadcast  = 0x400000
	darwinRTFMulticast  = 0x800000
	darwinRTFIfScope    = 0x1000000
	darwinRTFCondemned  = 0x2000000
	darwinRTFDead       = 0x20000000
	darwinRouteDisallow = darwinRTFBlackhole | darwinRTFReject | darwinRTFHost | darwinRTFBroadcast |
		darwinRTFMulticast | darwinRTFWasCloned | darwinRTFCondemned | darwinRTFDead
)

const (
	// BSD routing entries carry no numeric metric comparable to Linux/Windows.
	// Rank global default routes ahead of interface-scoped (RTF_IFSCOPE) defaults
	// so the OS-selected primary uplink leads while secondary routed interfaces
	// keep their public IPv6 eligibility.
	darwinRouteMetricGlobal uint32 = 0
	darwinRouteMetricScoped uint32 = 1
)

// RFC 4291 §2.6.1 link-local subnet-router anycast (zero interface ID). macOS
// installs synthetic IPv6 placeholder routes targeting fe80::%utunN (UGcIg) on
// idle system tunnels; it is never a unicast default router address.
var darwinLinkLocalAnycastGateway = netip.MustParseAddr("fe80::")

var (
	darwinIPv4HalfMask = netip.AddrFrom4([4]byte{0x80})
	darwinIPv4Upper    = netip.AddrFrom4([4]byte{0x80})
	darwinIPv6HalfMask = func() netip.Addr {
		var b [16]byte
		b[0] = 0x80
		return netip.AddrFrom16(b)
	}()
)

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

type darwinGatewayKind uint8

const (
	darwinGatewayNone darwinGatewayKind = iota
	darwinGatewayInet
	darwinGatewayLink
	darwinGatewayOther
)

// darwinRouteRow is one decoded BSD routing-table entry.
type darwinRouteRow struct {
	Index   int
	Flags   int
	Failed  bool
	HasDst  bool
	Dst     netip.Addr
	HasMask bool
	Mask    netip.Addr
	// MaskValid is false when a netmask sockaddr is present but is not an
	// internet address of the destination family.
	MaskValid        bool
	GatewayKind      darwinGatewayKind
	Gateway          netip.Addr
	GatewayLinkIndex int
	GatewayZone      int
	IFPIndex         int
}

type darwinPrefixClass uint8

const (
	darwinPrefixNone darwinPrefixClass = iota
	darwinPrefixDefault
	darwinPrefixLowerHalf
	darwinPrefixUpperHalf
)

type darwinCandidate struct {
	route  Route
	scoped bool
}

type darwinHalfKey struct {
	family  int
	index   int
	gateway netip.Addr
	scoped  bool
}

// darwinRouteCollector accumulates eligible default routes, deduplicating
// scoped and global copies of the same interface/gateway pair.
type darwinRouteCollector struct {
	candidates []darwinCandidate
	seen       map[darwinRouteKey]int
	halves     map[darwinHalfKey]uint8
	halfRoute  map[darwinHalfKey]darwinCandidate
}

func (c *darwinRouteCollector) add(candidate darwinCandidate) {
	key := darwinRouteKey{family: candidate.route.Family, index: candidate.route.InterfaceIndex, gateway: candidate.route.Gateway}
	if pos, exists := c.seen[key]; exists {
		if candidate.route.Metric < c.candidates[pos].route.Metric {
			c.candidates[pos].route.Metric = candidate.route.Metric
			c.candidates[pos].scoped = candidate.scoped
		}
		return
	}
	c.seen[key] = len(c.candidates)
	c.candidates = append(c.candidates, candidate)
}

// decode returns the eligible default-route candidate for one routing entry.
// Split-default halves (/1) are reported separately and only become defaults
// when their complementary half exists on the same interface and gateway.
func darwinRouteCandidate(row darwinRouteRow, interfaces map[int]darwinInterface) (darwinCandidate, darwinPrefixClass, bool) {
	if row.Failed || row.Flags&darwinRTFUp == 0 || row.Flags&darwinRouteDisallow != 0 {
		return darwinCandidate{}, darwinPrefixNone, false
	}
	family, class := darwinRoutePrefix(row)
	if class == darwinPrefixNone {
		return darwinCandidate{}, darwinPrefixNone, false
	}
	index, rawGateway := darwinRouteTarget(row, family)
	if index <= 0 {
		return darwinCandidate{}, darwinPrefixNone, false
	}
	iface, active := interfaces[index]
	if !active {
		return darwinCandidate{}, darwinPrefixNone, false
	}
	gateway, eligible := darwinNormalizeRouteGateway(row.Flags, iface, rawGateway)
	if !eligible {
		return darwinCandidate{}, darwinPrefixNone, false
	}
	scoped := row.Flags&darwinRTFIfScope != 0
	metric := darwinRouteMetricGlobal
	if scoped {
		metric = darwinRouteMetricScoped
	}
	return darwinCandidate{
		route:  Route{InterfaceIndex: index, Gateway: gateway, Family: family, Metric: metric},
		scoped: scoped,
	}, class, true
}

func (c *darwinRouteCollector) noteHalf(candidate darwinCandidate, class darwinPrefixClass) {
	key := darwinHalfKey{
		family:  candidate.route.Family,
		index:   candidate.route.InterfaceIndex,
		gateway: candidate.route.Gateway,
		scoped:  candidate.scoped,
	}
	if class == darwinPrefixLowerHalf {
		c.halves[key] |= 1
	} else {
		c.halves[key] |= 2
	}
	if _, ok := c.halfRoute[key]; !ok {
		c.halfRoute[key] = candidate
	}
}

func darwinDefaultRoutes(rows []darwinRouteRow, interfaces map[int]darwinInterface) []Route {
	c := &darwinRouteCollector{
		seen:      make(map[darwinRouteKey]int),
		halves:    make(map[darwinHalfKey]uint8),
		halfRoute: make(map[darwinHalfKey]darwinCandidate),
	}
	for _, row := range rows {
		candidate, class, ok := darwinRouteCandidate(row, interfaces)
		if !ok {
			continue
		}
		if class == darwinPrefixDefault {
			c.add(candidate)
			continue
		}
		c.noteHalf(candidate, class)
	}

	// macOS VPN clients such as wg-quick install AllowedIPs 0.0.0.0/0 as the
	// complementary pair 0/1 + 128/1 (and ::/1 + 8000::/1) on utun so the
	// physical default route can stay installed underneath.
	splitGlobal := make(map[int]bool)        // family -> a global split default exists
	splitInterfaces := make(map[[2]int]bool) // {family, index} carrying a global split default
	for key, mask := range c.halves {
		if mask != 3 {
			continue
		}
		c.add(c.halfRoute[key])
		if !key.scoped {
			splitGlobal[key.family] = true
			splitInterfaces[[2]int{key.family, key.index}] = true
		}
	}

	routes := make([]Route, 0, len(c.candidates))
	for _, candidate := range c.candidates {
		route := candidate.route
		// A complementary /1 pair is more specific than any /0, so unscoped /0
		// defaults on other interfaces no longer carry unscoped traffic. Keep
		// them as secondary evidence behind the split default.
		if splitGlobal[route.Family] && !candidate.scoped && route.Metric == darwinRouteMetricGlobal &&
			!splitInterfaces[[2]int{route.Family, route.InterfaceIndex}] {
			route.Metric = darwinRouteMetricScoped
		}
		routes = append(routes, route)
	}
	return routes
}

func darwinRoutePrefix(row darwinRouteRow) (int, darwinPrefixClass) {
	if !row.HasDst || !row.Dst.IsValid() {
		return 0, darwinPrefixNone
	}
	dst := row.Dst.Unmap()
	family := 6
	if dst.Is4() {
		family = 4
	} else if !dst.Is6() {
		return 0, darwinPrefixNone
	}
	if row.HasMask {
		if !row.MaskValid || !row.Mask.IsValid() {
			return 0, darwinPrefixNone
		}
		mask := row.Mask.Unmap()
		if mask.Is4() != dst.Is4() {
			return 0, darwinPrefixNone
		}
		switch {
		case mask.IsUnspecified() && dst.IsUnspecified():
			return family, darwinPrefixDefault
		case family == 4 && mask == darwinIPv4HalfMask && dst.IsUnspecified():
			return family, darwinPrefixLowerHalf
		case family == 4 && mask == darwinIPv4HalfMask && dst == darwinIPv4Upper:
			return family, darwinPrefixUpperHalf
		case family == 6 && mask == darwinIPv6HalfMask && dst.IsUnspecified():
			return family, darwinPrefixLowerHalf
		case family == 6 && mask == darwinIPv6HalfMask && dst == darwinIPv6HalfMask:
			return family, darwinPrefixUpperHalf
		}
		return family, darwinPrefixNone
	}
	if dst.IsUnspecified() {
		return family, darwinPrefixDefault
	}
	return family, darwinPrefixNone
}

// darwinNormalizeRouteGateway distinguishes genuine default egress routes from
// macOS synthetic placeholder routes (fe80::%utunN, UGcIg) and interface-scoped
// or broadcast-interface on-link cloning routes (e.g., default link#N UCSIg on
// bridge100 from container/VM hypervisors or Internet Sharing).
func darwinNormalizeRouteGateway(flags int, iface darwinInterface, gateway netip.Addr) (netip.Addr, bool) {
	if gateway.IsValid() && (gateway.IsLoopback() || gateway.IsMulticast()) {
		return netip.Addr{}, false
	}
	hasUnicastGateway := flags&darwinRTFGateway != 0 &&
		gateway.IsValid() &&
		gateway.WithZone("") != darwinLinkLocalAnycastGateway
	if hasUnicastGateway {
		return gateway, true
	}
	// Interface-routed /0 defaults without a unicast next hop (including global
	// utun routes carrying LinkAddr or the fe80:: zero-IID placeholder) are only
	// eligible as non-scoped global tunnel defaults.
	scoped := flags&darwinRTFIfScope != 0
	isTunnel := iface.flags&net.FlagPointToPoint != 0 || iface.class == ClassVPN
	if !scoped && isTunnel {
		return netip.Addr{}, true
	}
	return netip.Addr{}, false
}

func darwinRouteTarget(row darwinRouteRow, family int) (int, netip.Addr) {
	index := row.Index
	gateway, gwLinkIndex, gwZone := darwinRouteGateway(row, family)
	if index <= 0 {
		index = gwLinkIndex
	}
	if index <= 0 && row.IFPIndex > 0 {
		index = row.IFPIndex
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

func darwinRouteGateway(row darwinRouteRow, family int) (gateway netip.Addr, linkIndex, gwZone int) {
	switch row.GatewayKind {
	case darwinGatewayInet:
		ip := row.Gateway.Unmap()
		if (family == 4 && ip.Is4()) || (family == 6 && ip.Is6()) {
			if !ip.IsUnspecified() {
				return ip, 0, row.GatewayZone
			}
		}
	case darwinGatewayLink:
		if row.GatewayLinkIndex > 0 {
			return netip.Addr{}, row.GatewayLinkIndex, 0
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
