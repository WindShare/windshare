package networkstate

// Intentionally compiled without a windows build constraint (and without the
// *_windows.go filename suffix) so pure Windows route-filtering rules run under
// cross-platform go test -race on non-Windows hosts as well.

import (
	"math"
	"net/netip"
	"slices"
	"strconv"
)

type windowsAdapterMetricKey struct {
	index  int
	family int
}

func (m mainTable) windowsState(addresses []Address, weakHostSend func(routeLink) bool) State {
	state := State{Addresses: addresses, Routes: m.candidateDefaults()}
	// WeakHostSend is a property of the outgoing interface. Only query it
	// for links that could carry traffic bound to another local adapter.
	for _, routes := range [][]Route{m.defaults, m.lower, m.upper} {
		for _, r := range routes {
			link := r.link()
			if _, checked := m.strongHost[link]; checked || !slices.ContainsFunc(addresses, func(a Address) bool {
				return a.InterfaceIndex != link.index && a.IP.IsGlobalUnicast() && r.matchesSource(a.IP)
			}) {
				continue
			}
			if m.strongHost == nil {
				m.strongHost = make(map[routeLink]bool)
			}
			m.strongHost[link] = !weakHostSend(link)
		}
	}
	// Preserve the original competition until the observer has removed
	// unusable sources, including duplicates on a different adapter.
	if m.strongHost != nil || len(m.lower) != 0 || len(m.upper) != 0 {
		state.table = &m
	}
	return state
}

// windowsForwardRow carries the decoded fields of a Windows MIB_IPFORWARD_ROW2
// needed to select active default egress routes.
type windowsForwardRow struct {
	InterfaceIndex uint32
	Destination    netip.Addr
	PrefixLength   uint8
	NextHop        netip.Addr
	ValidLifetime  uint32
	Metric         uint32
	Loopback       uint8
}

func (m *mainTable) addWindowsRoute(row windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) {
	if row.InterfaceIndex == 0 || row.PrefixLength > 1 || row.ValidLifetime == 0 || row.Loopback != 0 {
		return
	}
	dest := row.Destination
	if !dest.IsValid() || dest.Is4In6() {
		return
	}
	family := 6
	if dest.Is4() {
		family = 4
	}
	coverage := defaultCoverage(dest, row.PrefixLength)
	if coverage == 0 {
		return
	}
	index := int(row.InterfaceIndex)
	ifaceMetric, active := metrics[windowsAdapterMetricKey{index: index, family: family}]
	if !active {
		return
	}
	gateway, ok := row.gateway()
	if !ok {
		return
	}
	m.add(Route{
		InterfaceIndex:  index,
		Gateway:         gateway,
		Family:          family,
		Metric:          saturatingAddUint32(row.Metric, ifaceMetric),
		destinationBits: row.PrefixLength,
	}, coverage)
}

// The default table and a destination lookup must agree on whether a
// gateway exists and which interface scopes a link-local router.
func (row windowsForwardRow) gateway() (netip.Addr, bool) {
	hop := row.NextHop
	switch {
	case !hop.IsValid():
		return netip.Addr{}, true
	case hop.Is4In6() || hop.Is4() != row.Destination.Is4() || hop.IsLoopback() || hop.IsMulticast():
		return netip.Addr{}, false
	case hop.IsUnspecified():
		return netip.Addr{}, true
	case hop.Is6() && hop.IsLinkLocalUnicast():
		hop = hop.WithZone(strconv.Itoa(int(row.InterfaceIndex)))
	}
	return hop, true
}

func saturatingAddUint32(a, b uint32) uint32 {
	if a > math.MaxUint32-b {
		return math.MaxUint32
	}
	return a + b
}
