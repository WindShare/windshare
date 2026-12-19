// Package hostaddress selects the bounded local addresses used by native ICE paths.
package hostaddress

import (
	"cmp"
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

var (
	// RFC 2544 benchmarking space is non-global; on VPN/TUN interfaces it is
	// overwhelmingly used by local proxy Fake-IP adapters that never accept
	// inbound ICE checks.
	benchmarkAddressPrefix = netip.MustParsePrefix("198.18.0.0/15")
	// RFC 6598 shared address space (CGNAT / mesh VPN overlays like Tailscale).
	sharedAddressPrefix = netip.MustParsePrefix("100.64.0.0/10")
)

const (
	interfaceClassPhysical = 0
	interfaceClassUnknown  = 1
	interfaceClassVirtual  = 2
	interfaceClassVPN      = 3

	bucketTierRoutedNonVPN            = 0
	bucketTierCrossFamilyRoutedNonVPN = 1
	bucketTierRoutedVPN               = 2
	bucketTierUnroutedOther           = 3
	bucketTierUnroutedVPN             = 4
	bucketTierUnroutedVirtual         = 5
	bucketTierCount                   = 6

	addressScopeGlobal    = 0
	addressScopePrivate   = 1
	addressScopeLinkLocal = 2
)

type addressBucketKey struct {
	index int
	v6    bool
}

type addressBucketInfo struct {
	key       addressBucketKey
	metric    uint32
	classRank int
}

type routeMetricIndex struct {
	byFamily    map[[2]int]uint32
	byInterface map[int]uint32
}

type orderedAddressBuckets struct {
	primary  []addressBucketKey
	fallback []addressBucketKey
}

// Candidate retains interface ownership even when the same IP is present
// on two adapters. Socket allocation only needs the IP projection.
type Candidate struct {
	IP             netip.Addr
	InterfaceIndex int
}

func Candidates(addresses []networkstate.Address, routes []networkstate.Route) []Candidate {
	return selectValues(addresses, routes, func(ip netip.Addr, index int) Candidate {
		return Candidate{IP: ip, InterfaceIndex: index}
	})
}

func Select(addresses []networkstate.Address, routes []networkstate.Route) []netip.Addr {
	return selectValues(addresses, routes, func(ip netip.Addr, _ int) netip.Addr { return ip })
}

// Allocation is bounded before opening sockets. Routed, LAN, and VPN buckets
// interleave across interface/family so one multi-IP NIC cannot starve IPv6 or
// overlays; unrouted host-local virtual switches only consume leftover slots.
func selectValues[T any](addresses []networkstate.Address, routes []networkstate.Route, project func(netip.Addr, int) T) []T {
	eligible := filterEligibleAddresses(addresses)
	routeMetrics := indexDefaultRoutes(routes)
	groups, bucketClass := groupAddressBuckets(eligible)
	ordered := orderAddressBuckets(groups, bucketClass, routeMetrics)
	result := make([]T, 0, min(len(eligible), socketauthority.MaxAddressesPerPath))
	result = appendInterleavedBuckets(result, ordered.primary, groups, project)
	return appendInterleavedBuckets(result, ordered.fallback, groups, project)
}

func filterEligibleAddresses(addresses []networkstate.Address) []networkstate.Address {
	if len(addresses) == 0 {
		return nil
	}
	// RFC 8445 §5.1.1.1 forbids loopback host candidates, and forbids IPv6
	// link-local host candidates when mDNS hiding is inactive (pionpeer uses
	// MulticastDNSModeQueryOnly, where Pion suppresses IPv6 link-local candidates).
	// Local proxy Fake-IP TUN addresses are also excluded to avoid dead sockets
	// and wasted candidate traffic; physical/non-VPN RFC 2544 networks, overlay
	// VPNs (Tailscale/WireGuard), RFC 1918, and IPv6 ULA remain eligible.
	filtered := make([]networkstate.Address, 0, len(addresses))
	for _, a := range addresses {
		ip := a.IP.Unmap()
		if !ip.IsValid() ||
			ip.IsLoopback() ||
			(ip.Is6() && ip.IsLinkLocalUnicast()) ||
			isFakeIPTunnelAddress(a.Class, ip) {
			continue
		}
		a.IP = ip
		filtered = append(filtered, a)
	}
	return filtered
}

// isFakeIPTunnelAddress scopes the RFC 2544 Fake-IP heuristic to VPN/TUN
// interfaces (Windows Wintun, Linux tun, macOS utun) so physical or bridged
// networks reusing 198.18.0.0/15 for isolated LANs or labs remain reachable.
func isFakeIPTunnelAddress(class string, ip netip.Addr) bool {
	return class == networkstate.ClassVPN && benchmarkAddressPrefix.Contains(ip.Unmap())
}

func indexDefaultRoutes(routes []networkstate.Route) routeMetricIndex {
	index := routeMetricIndex{
		byFamily:    make(map[[2]int]uint32, len(routes)),
		byInterface: make(map[int]uint32, len(routes)),
	}
	for _, route := range routes {
		if route.InterfaceIndex <= 0 || (route.Family != 4 && route.Family != 6) {
			continue
		}
		fk := [2]int{route.InterfaceIndex, route.Family}
		if current, exists := index.byFamily[fk]; !exists || route.Metric < current {
			index.byFamily[fk] = route.Metric
		}
		if current, exists := index.byInterface[route.InterfaceIndex]; !exists || route.Metric < current {
			index.byInterface[route.InterfaceIndex] = route.Metric
		}
	}
	return index
}

func groupAddressBuckets(
	addresses []networkstate.Address,
) (map[addressBucketKey][]netip.Addr, map[addressBucketKey]int) {
	groups := make(map[addressBucketKey][]netip.Addr)
	bucketClass := make(map[addressBucketKey]int)
	for _, address := range addresses {
		k := addressBucketKey{index: address.InterfaceIndex, v6: address.IP.Is6()}
		rank := interfaceClassRank(address.Class)
		if existing, ok := bucketClass[k]; !ok || rank < existing {
			bucketClass[k] = rank
		}
		groups[k] = append(groups[k], address.IP)
	}
	// Within a single interface/family bucket, emit global unicast addresses
	// before ULA/RFC 1918/CGNAT/RFC 2544 and IPv4 link-local addresses.
	for k, ips := range groups {
		slices.SortFunc(ips, compareBucketIPs)
		groups[k] = ips
	}
	return groups, bucketClass
}

// Partition buckets by priority tier and interleave IPv4/IPv6 within each tier
// so non-VPN default-route uplinks lead both families and unrouted non-virtual
// LANs precede overlay VPNs. Unrouted virtual switches stay in a fallback phase
// so host-local bridges cannot outrank or evict extra IPs on real/VPN NICs.
func orderAddressBuckets(
	groups map[addressBucketKey][]netip.Addr,
	bucketClass map[addressBucketKey]int,
	routes routeMetricIndex,
) orderedAddressBuckets {
	var tierFamilies [bucketTierCount][2][]addressBucketInfo
	for k := range groups {
		family, familySlot := 4, 0
		if k.v6 {
			family, familySlot = 6, 1
		}
		classRank := bucketClass[k]
		tier, metric := classifyBucket(k.index, family, classRank, routes)
		tierFamilies[tier][familySlot] = append(tierFamilies[tier][familySlot], addressBucketInfo{
			key:       k,
			metric:    metric,
			classRank: classRank,
		})
	}
	var ordered orderedAddressBuckets
	for tier := range bucketTierCount {
		for familySlot := range 2 {
			slices.SortFunc(tierFamilies[tier][familySlot], compareBucketInfo)
		}
		target := &ordered.primary
		if tier == bucketTierUnroutedVirtual {
			target = &ordered.fallback
		}
		v4 := tierFamilies[tier][0]
		v6 := tierFamilies[tier][1]
		for i := 0; i < max(len(v4), len(v6)); i++ {
			if i < len(v4) {
				*target = append(*target, v4[i].key)
			}
			if i < len(v6) {
				*target = append(*target, v6[i].key)
			}
		}
	}
	return ordered
}

func compareBucketInfo(a, b addressBucketInfo) int {
	if n := cmp.Compare(a.metric, b.metric); n != 0 {
		return n
	}
	if n := cmp.Compare(a.classRank, b.classRank); n != 0 {
		return n
	}
	return cmp.Compare(a.key.index, b.key.index)
}

func appendInterleavedBuckets[T any](
	result []T,
	buckets []addressBucketKey,
	groups map[addressBucketKey][]netip.Addr,
	project func(netip.Addr, int) T,
) []T {
	const limit = socketauthority.MaxAddressesPerPath
	if len(buckets) == 0 || len(result) >= limit {
		return result
	}
	for round := 0; len(result) < limit; round++ {
		added := false
		for _, key := range buckets {
			if round < len(groups[key]) {
				result = append(result, project(groups[key][round], key.index))
				added = true
			}
			if len(result) == limit {
				return result
			}
		}
		if !added {
			return result
		}
	}
	return result
}

func interfaceClassRank(class string) int {
	switch class {
	case networkstate.ClassEthernet, networkstate.ClassWiFi:
		return interfaceClassPhysical
	case networkstate.ClassVirtual:
		return interfaceClassVirtual
	case networkstate.ClassVPN:
		return interfaceClassVPN
	default:
		return interfaceClassUnknown
	}
}

func classifyBucket(
	index int,
	family int,
	classRank int,
	routes routeMetricIndex,
) (int, uint32) {
	fMetric, hasFamilyRoute := routes.byFamily[[2]int{index, family}]
	anyMetric, hasAnyRoute := routes.byInterface[index]
	if classRank == interfaceClassVPN {
		if hasFamilyRoute {
			return bucketTierRoutedVPN, fMetric
		}
		if hasAnyRoute {
			return bucketTierRoutedVPN, anyMetric
		}
		return bucketTierUnroutedVPN, 0
	}
	if hasFamilyRoute {
		return bucketTierRoutedNonVPN, fMetric
	}
	if hasAnyRoute {
		return bucketTierCrossFamilyRoutedNonVPN, anyMetric
	}
	if classRank == interfaceClassVirtual {
		return bucketTierUnroutedVirtual, 0
	}
	return bucketTierUnroutedOther, 0
}

func compareBucketIPs(a, b netip.Addr) int {
	if n := cmp.Compare(addressScopeRank(a), addressScopeRank(b)); n != 0 {
		return n
	}
	return a.Compare(b)
}

func addressScopeRank(ip netip.Addr) int {
	ip = ip.Unmap()
	if ip.IsLinkLocalUnicast() {
		return addressScopeLinkLocal
	}
	if ip.IsPrivate() || sharedAddressPrefix.Contains(ip) || benchmarkAddressPrefix.Contains(ip) {
		return addressScopePrivate
	}
	return addressScopeGlobal
}
