package networkstate

import (
	"math"
	"net/netip"
	"strconv"
)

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

func windowsDefaultRoutes(rows []windowsForwardRow, metrics map[[2]int]uint32) []Route {
	var routes []Route
	for _, row := range rows {
		if row.PrefixLength != 0 || row.ValidLifetime == 0 || row.Loopback != 0 {
			continue
		}
		dest := row.Destination
		if !dest.IsValid() || !dest.IsUnspecified() {
			continue
		}
		family := 6
		if dest.Is4() {
			family = 4
		}
		index := int(row.InterfaceIndex)
		ifaceMetric, active := metrics[[2]int{index, family}]
		if !active {
			continue
		}
		gateway := row.NextHop
		if gateway.IsValid() {
			gateway = gateway.Unmap()
			if gateway.Is4() != (family == 4) {
				continue
			}
			switch {
			case gateway.IsUnspecified():
				gateway = netip.Addr{}
			case gateway.IsLoopback() || gateway.IsMulticast():
				continue
			case gateway.Is6() && gateway.IsLinkLocalUnicast():
				gateway = gateway.WithZone(strconv.Itoa(index))
			}
		}
		routes = append(routes, Route{
			InterfaceIndex: index,
			Gateway:        gateway,
			Family:         family,
			Metric:         saturatingAddUint32(row.Metric, ifaceMetric),
		})
	}
	return routes
}

func saturatingAddUint32(a, b uint32) uint32 {
	if a > math.MaxUint32-b {
		return math.MaxUint32
	}
	return a + b
}
