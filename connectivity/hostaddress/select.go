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
)

type addressTier int

const (
	bucketTierRoutedNonVPN addressTier = iota
	bucketTierCrossFamilyRoutedNonVPN
	bucketTierRoutedVPN
	bucketTierUnroutedOther
	bucketTierUnroutedVPN
	bucketTierUnroutedVirtual
	bucketTierCount
)

// An unrouted bridge must wait for spare capacity even if it offers the only IPv6 address.
func (t addressTier) fallbackOnly() bool { return t == bucketTierUnroutedVirtual }

const (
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
	route     networkstate.Route
	classRank int
}

type routePreferenceIndex struct {
	byAddress map[Candidate]networkstate.Route
	byFamily  map[addressBucketKey]networkstate.Route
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

// A host-only candidate is a last opportunity for direct checks. It never
// establishes a new family for public discovery or authorizes a mapping.
type Selection struct {
	Primary  []Candidate
	HostOnly Candidate
}

func (s Selection) SocketPlan() socketauthority.AddressPlan {
	plan := socketauthority.AddressPlan{Primary: make([]netip.Addr, 0, len(s.Primary)), HostOnly: s.HostOnly.IP}
	for _, c := range s.Primary {
		plan.Primary = append(plan.Primary, c.IP)
	}
	return plan
}

func Candidates(addresses []networkstate.Address, routes []networkstate.Route) Selection {
	selection, _ := selectCandidates(addresses, routes)
	return selection
}

func selectCandidates(addresses []networkstate.Address, routes []networkstate.Route) (Selection, routePreferenceIndex) {
	eligible := filterEligibleAddresses(addresses)
	groups, bucketClass := groupAddressBuckets(eligible)
	preferences := indexDefaultRoutes(routes, groups)
	standby, standbyTier := takeHostOnly(groups, bucketClass, preferences)
	ordered := orderAddressBuckets(groups, bucketClass, preferences)
	const limit = socketauthority.MaxAddressesPerPath
	result := make([]Candidate, 0, min(len(eligible), limit))
	// With no known routes keep family diversity ahead of duplicate LAN
	// aliases, but never displace a primary interface's first opportunity.
	budget := limit
	canReserve := standby.IP.IsValid() && !standbyTier.fallbackOnly()
	if canReserve && len(preferences.byAddress) == 0 && len(ordered.primary) < limit &&
		!slices.ContainsFunc(ordered.primary, func(k addressBucketKey) bool { return k.v6 }) {
		budget--
	}
	result = appendInterleavedBuckets(result, ordered.primary, groups, budget)
	if len(result) == limit {
		standby = Candidate{}
	}
	if standby.IP.IsValid() {
		budget = limit - 1
	}
	result = appendInterleavedBuckets(result, ordered.fallback, groups, budget)
	return Selection{Primary: result, HostOnly: standby}, preferences
}

func Select(addresses []networkstate.Address, routes []networkstate.Route) []netip.Addr {
	plan := Candidates(addresses, routes).SocketPlan()
	if plan.HostOnly.IsValid() {
		return append(plan.Primary, plan.HostOnly)
	}
	return plan.Primary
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
		if !ip.IsValid() || ip.IsUnspecified() || ip.IsMulticast() ||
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

func indexDefaultRoutes(routes []networkstate.Route, groups map[addressBucketKey][]netip.Addr) routePreferenceIndex {
	index := routePreferenceIndex{
		byAddress: make(map[Candidate]networkstate.Route, len(groups)),
		byFamily:  make(map[addressBucketKey]networkstate.Route, len(routes)),
	}
	for _, route := range routes {
		if route.InterfaceIndex <= 0 || (route.Family != 4 && route.Family != 6) {
			continue
		}
		key := addressBucketKey{index: route.InterfaceIndex, v6: route.Family == 6}
		// An eligible routed address identifies a real uplink for the
		// sibling family, without giving its neighbours a default route.
		uplink := !route.Source.IsValid()
		for _, ip := range groups[key] {
			if !route.AppliesTo(key.index, ip) {
				continue
			}
			uplink = true
			candidate := Candidate{IP: ip, InterfaceIndex: key.index}
			if best, ok := index.byAddress[candidate]; !ok || compareRoutes(route, best) < 0 {
				index.byAddress[candidate] = route
			}
		}
		if best, ok := index.byFamily[key]; uplink && (!ok || compareRoutes(route, best) < 0) {
			index.byFamily[key] = route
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
	return groups, bucketClass
}

// Partition buckets by priority tier and interleave IPv4/IPv6 within each tier
// so non-VPN default-route uplinks lead both families and unrouted non-virtual
// LANs precede overlay VPNs. Unrouted virtual switches stay in a fallback phase
// so host-local bridges cannot outrank or evict extra IPs on real/VPN NICs.
func orderAddressBuckets(
	groups map[addressBucketKey][]netip.Addr,
	bucketClass map[addressBucketKey]int,
	routes routePreferenceIndex,
) orderedAddressBuckets {
	var tierFamilies [bucketTierCount][2][]addressBucketInfo
	for k, ips := range groups {
		familySlot := 0
		if k.v6 {
			familySlot = 1
		}
		classRank := bucketClass[k]
		// The address budget can be exhausted during the first round.
		slices.SortFunc(ips, func(a, b netip.Addr) int {
			ra, okA := routes.byAddress[Candidate{IP: a, InterfaceIndex: k.index}]
			rb, okB := routes.byAddress[Candidate{IP: b, InterfaceIndex: k.index}]
			if okA != okB {
				if okA {
					return -1
				}
				return 1
			}
			// Public IPv6 can be the only path beyond the LAN even when a
			// private address has a cheaper main-table route.
			scope := cmp.Compare(addressScopeRank(a), addressScopeRank(b))
			if k.v6 && scope != 0 {
				return scope
			}
			return cmp.Or(compareRoutes(ra, rb), scope, a.Compare(b))
		})
		tier, route := classifyBucket(k, ips[0], classRank, routes)
		tierFamilies[tier][familySlot] = append(tierFamilies[tier][familySlot], addressBucketInfo{
			key:       k,
			route:     route,
			classRank: classRank,
		})
	}
	var ordered orderedAddressBuckets
	for tier := range bucketTierCount {
		for familySlot := range 2 {
			slices.SortFunc(tierFamilies[tier][familySlot], compareBucketInfo)
		}
		target := &ordered.primary
		if tier.fallbackOnly() {
			target = &ordered.fallback
		}
		v4 := tierFamilies[tier][0]
		v6 := tierFamilies[tier][1]
		// Policy and main defaults share the same family rotation. Keep a
		// main-table first choice without starving the other family.
		if len(v4) > 0 && len(v6) > 0 && v4[0].route.Origin != networkstate.RouteMain && v6[0].route.Origin == networkstate.RouteMain {
			v4, v6 = v6, v4
		}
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

// Policy metrics come from independent tables. An arbitrarily low metric
// there must not push ordinary main-table addresses behind policy sources.
func compareRoutes(a, b networkstate.Route) int {
	if (a.Origin == networkstate.RouteMain) != (b.Origin == networkstate.RouteMain) {
		return cmp.Compare(a.Origin, b.Origin)
	}
	return cmp.Compare(a.Metric, b.Metric)
}

func compareBucketInfo(a, b addressBucketInfo) int {
	if n := compareRoutes(a.route, b.route); n != 0 {
		return n
	}
	if n := cmp.Compare(a.classRank, b.classRank); n != 0 {
		return n
	}
	return cmp.Compare(a.key.index, b.key.index)
}

func appendInterleavedBuckets(
	result []Candidate,
	buckets []addressBucketKey,
	groups map[addressBucketKey][]netip.Addr,
	limit int,
) []Candidate {
	if len(buckets) == 0 || len(result) >= limit {
		return result
	}
	for round := 0; len(result) < limit; round++ {
		added := false
		for _, key := range buckets {
			if round < len(groups[key]) {
				result = append(result, Candidate{IP: groups[key][round], InterfaceIndex: key.index})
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
	key addressBucketKey, first netip.Addr,
	classRank int,
	routes routePreferenceIndex,
) (addressTier, networkstate.Route) {
	route, direct := routes.byAddress[Candidate{IP: first, InterfaceIndex: key.index}]
	if !direct {
		route = routes.byFamily[addressBucketKey{index: key.index, v6: !key.v6}]
	}
	return bucketTier(classRank, direct, route.InterfaceIndex > 0), route
}

func bucketTier(classRank int, direct, uplink bool) addressTier {
	switch {
	case classRank == interfaceClassVPN:
		if uplink {
			return bucketTierRoutedVPN
		}
		return bucketTierUnroutedVPN
	case direct:
		return bucketTierRoutedNonVPN
	case uplink:
		return bucketTierCrossFamilyRoutedNonVPN
	case classRank == interfaceClassVirtual:
		return bucketTierUnroutedVirtual
	default:
		return bucketTierUnroutedOther
	}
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
