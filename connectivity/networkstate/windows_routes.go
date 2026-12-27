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
	// Pairing loses per-half costs and competing partial redirects. Keep
	// both lookups when a source bind constrains the eligible interfaces.
	if m.strongHost != nil || len(m.lower) != 0 || len(m.upper) != 0 {
		state.boundExits, _ = m.resolve(addresses)
	}
	if m.strongHost != nil {
		m.strongHost = nil
		state.unboundExits, _ = m.resolve(addresses)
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
	gateway := row.NextHop
	if gateway.IsValid() {
		if gateway.Is4In6() || gateway.Is4() != (family == 4) {
			return
		}
		switch {
		case gateway.IsUnspecified():
			gateway = netip.Addr{}
		case gateway.IsLoopback() || gateway.IsMulticast():
			return
		case gateway.Is6() && gateway.IsLinkLocalUnicast():
			gateway = gateway.WithZone(strconv.Itoa(index))
		}
	}
	m.add(Route{
		InterfaceIndex:  index,
		Gateway:         gateway,
		Family:          family,
		Metric:          saturatingAddUint32(row.Metric, ifaceMetric),
		destinationBits: row.PrefixLength,
	}, coverage)
}

func saturatingAddUint32(a, b uint32) uint32 {
	if a > math.MaxUint32-b {
		return math.MaxUint32
	}
	return a + b
}
