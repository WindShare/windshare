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

func windowsDefaultRoute(row windowsForwardRow, metrics map[windowsAdapterMetricKey]uint32) (Route, bool) {
	if row.InterfaceIndex == 0 || row.PrefixLength != 0 || row.ValidLifetime == 0 || row.Loopback != 0 {
		return Route{}, false
	}
	dest := row.Destination
	if !dest.IsValid() || !dest.IsUnspecified() {
		return Route{}, false
	}
	family := 6
	if dest.Is4() {
		family = 4
	}
	index := int(row.InterfaceIndex)
	ifaceMetric, active := metrics[windowsAdapterMetricKey{index: index, family: family}]
	if !active {
		return Route{}, false
	}
	gateway := row.NextHop
	if gateway.IsValid() {
		if gateway.Is4In6() || gateway.Is4() != (family == 4) {
			return Route{}, false
		}
		switch {
		case gateway.IsUnspecified():
			gateway = netip.Addr{}
		case gateway.IsLoopback() || gateway.IsMulticast():
			return Route{}, false
		case gateway.Is6() && gateway.IsLinkLocalUnicast():
			gateway = gateway.WithZone(strconv.Itoa(index))
		}
	}
	return Route{
		InterfaceIndex: index,
		Gateway:        gateway,
		Family:         family,
		Metric:         saturatingAddUint32(row.Metric, ifaceMetric),
	}, true
}

func saturatingAddUint32(a, b uint32) uint32 {
	if a > math.MaxUint32-b {
		return math.MaxUint32
	}
	return a + b
}
