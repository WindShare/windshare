package gateway

import (
	"net/netip"
	"strconv"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
)

func EgressID(index int) string { return strconv.Itoa(index) }

// Defaults uses only OS-reported default routers. DHCP/configured PCP groups
// can replace this fallback using DiscoverPCP; nothing scans guessed subnets.
//
// When observe is non-nil, returned gateways may invoke it concurrently across
// independent resources and gateways (including concurrently with
// reachability.Authority.Observe when the same callback is shared). Callers
// must pass a concurrency-safe, non-blocking callback that does not reenter
// Authority.
func Defaults(snapshot networkstate.Snapshot, observe func(r.Event)) []r.Gateway {
	var gateways []r.Gateway
	addresses := snapshot.Addresses()
	primaryIPv4UPnP := make(map[string]*upnp.Auto)
	for _, route := range snapshot.Routes() {
		if !route.Gateway.IsValid() || route.Gateway.IsUnspecified() {
			continue
		}
		egress := EgressID(route.InterfaceIndex)
		server := netip.AddrPortFrom(route.Gateway, controlPort)
		gateways = append(gateways, &PCP{Server: server, Egress: egress})
		if route.Gateway.Is4() {
			gateways = append(gateways, &NATPMP{Server: server, Egress: egress})
		}
		if local, ok := discoverySource(addresses, route); ok {
			auto := &upnp.Auto{Gateway: route.Gateway, Egress: egress, DiscoveryLocal: local, Observe: observe}
			if route.Gateway.Is4() {
				if primaryIPv4UPnP[egress] == nil {
					primaryIPv4UPnP[egress] = auto
				}
			} else if compat := primaryIPv4UPnP[egress]; compat != nil {
				// Snapshot routes sort IPv4 before IPv6, so the primary IPv4
				// UPnP gateway for this egress is already registered.
				auto.AttachIPv4Compat(compat)
			}
			gateways = append(gateways, auto)
		}
	}
	return gateways
}

// Only an on-link router can be identified by link-scoped SSDP. A router's
// other addresses are not evidence that they belong to this default route.
func discoverySource(addresses []networkstate.Address, route networkstate.Route) (netip.Addr, bool) {
	zone := EgressID(route.InterfaceIndex)
	for _, address := range addresses {
		if address.InterfaceIndex != route.InterfaceIndex {
			continue
		}
		ip := address.IP
		if route.Gateway.Is4() && ip.Is4() {
			return ip, true
		}
		if route.Gateway.Is6() && route.Gateway.IsLinkLocalUnicast() && route.Gateway.Zone() == zone &&
			ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == zone {
			return ip, true
		}
	}
	return netip.Addr{}, false
}
