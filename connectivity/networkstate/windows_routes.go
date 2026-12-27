package networkstate

// Intentionally compiled without a windows build constraint (and without the
// *_windows.go filename suffix) so pure Windows route-filtering rules run under
// cross-platform go test -race on non-Windows hosts as well.

import (
	"math"
	"net/netip"
	"strconv"
)

type windowsAdapterMetricKey struct {
	index  int
	family int
}

type windowsCoverage uint8

const (
	windowsDefault windowsCoverage = 1 << iota
	windowsLowerHalf
	windowsUpperHalf
	windowsSplit = windowsLowerHalf | windowsUpperHalf
)

var (
	windowsIPv4UpperHalf = netip.MustParseAddr("128.0.0.0")
	windowsIPv6UpperHalf = netip.MustParseAddr("8000::")
)

type windowsSplitKey struct {
	family         int
	interfaceIndex int
	gateway        netip.Addr
}

type windowsSplitEntry struct {
	coverage    windowsCoverage
	lowerMetric uint32
	upperMetric uint32
}

// OpenVPN (redirect-gateway def1) and TUN-based VPN clients (Wintun, WireGuard)
// commonly override the physical /0 default with complementary /1 halves
// (0.0.0.0/1 + 128.0.0.0/1, ::/1 + 8000::/1) without removing the /0 route.
type windowsRouteCollector struct {
	routes []Route
	order  []windowsSplitKey
	splits map[windowsSplitKey]windowsSplitEntry
}

func (c *windowsRouteCollector) add(row windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) {
	route, coverage, ok := parseWindowsRoute(row, metrics)
	if !ok {
		return
	}
	if coverage == windowsDefault {
		c.routes = append(c.routes, route)
		return
	}
	if c.splits == nil {
		c.splits = make(map[windowsSplitKey]windowsSplitEntry)
	}
	key := windowsSplitKey{
		family:         route.Family,
		interfaceIndex: route.InterfaceIndex,
		gateway:        route.Gateway,
	}
	entry, seen := c.splits[key]
	if !seen {
		c.order = append(c.order, key)
	}
	if coverage == windowsLowerHalf && (entry.coverage&windowsLowerHalf == 0 || route.Metric < entry.lowerMetric) {
		entry.lowerMetric = route.Metric
	}
	if coverage == windowsUpperHalf && (entry.coverage&windowsUpperHalf == 0 || route.Metric < entry.upperMetric) {
		entry.upperMetric = route.Metric
	}
	entry.coverage |= coverage
	c.splits[key] = entry
}

func (c *windowsRouteCollector) defaults() []Route {
	routes := make([]Route, len(c.routes), len(c.routes)+len(c.order))
	copy(routes, c.routes)
	for _, key := range c.order {
		entry := c.splits[key]
		if entry.coverage != windowsSplit {
			continue
		}
		routes = append(routes, Route{
			InterfaceIndex: key.interfaceIndex,
			Gateway:        key.gateway,
			Family:         key.family,
			Metric:         max(entry.lowerMetric, entry.upperMetric),
		})
	}
	return routes
}

func collectWindowsDefaultRoutes(rows []windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) []Route {
	var collector windowsRouteCollector
	for _, row := range rows {
		collector.add(row, metrics)
	}
	return collector.defaults()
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

func parseWindowsRoute(row windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) (Route, windowsCoverage, bool) {
	if row.InterfaceIndex == 0 || row.PrefixLength > 1 || row.ValidLifetime == 0 || row.Loopback != 0 {
		return Route{}, 0, false
	}
	dest := row.Destination
	if !dest.IsValid() || dest.Is4In6() {
		return Route{}, 0, false
	}
	family := 6
	if dest.Is4() {
		family = 4
	}
	coverage := windowsRouteCoverage(row.PrefixLength, family, dest)
	if coverage == 0 {
		return Route{}, 0, false
	}
	index := int(row.InterfaceIndex)
	ifaceMetric, active := metrics[windowsAdapterMetricKey{index: index, family: family}]
	if !active {
		return Route{}, 0, false
	}
	gateway := row.NextHop
	if gateway.IsValid() {
		if gateway.Is4In6() || gateway.Is4() != (family == 4) {
			return Route{}, 0, false
		}
		switch {
		case gateway.IsUnspecified():
			gateway = netip.Addr{}
		case gateway.IsLoopback() || gateway.IsMulticast():
			return Route{}, 0, false
		case gateway.Is6() && gateway.IsLinkLocalUnicast():
			gateway = gateway.WithZone(strconv.Itoa(index))
		}
	}
	return Route{
		InterfaceIndex: index,
		Gateway:        gateway,
		Family:         family,
		Metric:         saturatingAddUint32(row.Metric, ifaceMetric),
	}, coverage, true
}

func windowsRouteCoverage(prefixLen uint8, family int, dest netip.Addr) windowsCoverage {
	switch prefixLen {
	case 0:
		if dest.IsUnspecified() {
			return windowsDefault
		}
		return 0
	case 1:
		if dest.IsUnspecified() {
			return windowsLowerHalf
		}
		if (family == 4 && dest == windowsIPv4UpperHalf) || (family == 6 && dest == windowsIPv6UpperHalf) {
			return windowsUpperHalf
		}
		return 0
	default:
		return 0
	}
}

func saturatingAddUint32(a, b uint32) uint32 {
	if a > math.MaxUint32-b {
		return math.MaxUint32
	}
	return a + b
}
