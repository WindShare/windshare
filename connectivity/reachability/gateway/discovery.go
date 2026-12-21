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
	routes, addresses := snapshot.Routes(), snapshot.Addresses()
	bindings := routerSources(routes)
	seen := make(map[router]bool)
	var gateways []r.Gateway
	for _, route := range routes {
		if !route.Gateway.IsValid() || route.Gateway.IsUnspecified() {
			continue
		}
		key := router{route.InterfaceIndex, route.Gateway}
		if seen[key] {
			continue
		}
		seen[key] = true
		sources := bindings[key]
		egress := EgressID(route.InterfaceIndex)
		server := netip.AddrPortFrom(route.Gateway, controlPort)
		gateways = append(gateways, &PCP{Sources: sources, Server: server, Egress: egress, Observe: observe})
		if route.Gateway.Is4() {
			gateways = append(gateways, &NATPMP{Sources: sources, Server: server, Egress: egress})
		}
		if local, ok := discoverySource(addresses, route, sources); ok {
			gateways = append(gateways, &upnp.Auto{
				Sources:        sources,
				Gateway:        route.Gateway,
				Egress:         egress,
				DiscoveryLocal: local,
				Observe:        observe,
			})
		}
	}
	return gateways
}

type router struct {
	index   int
	gateway netip.Addr
}

// The snapshot resolves overlapping routes to individual local addresses.
// Collect the entire set before de-duplicating gateways in preference order.
func routerSources(routes []networkstate.Route) map[router]r.GatewaySources {
	var bindings map[router]r.GatewaySources
	for _, route := range routes {
		if !route.Source.IsSingleIP() || !route.Gateway.IsValid() {
			continue
		}
		if bindings == nil {
			bindings = make(map[router]r.GatewaySources)
		}
		key := router{route.InterfaceIndex, route.Gateway}
		if bindings[key] == nil {
			bindings[key] = make(r.GatewaySources)
		}
		bindings[key][route.Source.Addr()] = struct{}{}
	}
	return bindings
}

// Only an on-link router can be identified by link-scoped SSDP. A router's
// other addresses are not evidence that they belong to this default route.
func discoverySource(addresses []networkstate.Address, route networkstate.Route, sources r.GatewaySources) (netip.Addr, bool) {
	zone := EgressID(route.InterfaceIndex)
	for _, address := range addresses {
		if address.InterfaceIndex != route.InterfaceIndex {
			continue
		}
		ip := address.IP
		if route.Gateway.Is4() && ip.Is4() && sources.Allows(ip) {
			return ip, true
		}
		// IPv6 SSDP must bind a link-local address even when only a
		// global source is eligible for the resulting firewall pinhole.
		if route.Gateway.Is6() && route.Gateway.IsLinkLocalUnicast() && route.Gateway.Zone() == zone &&
			ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == zone {
			return ip, true
		}
	}
	return netip.Addr{}, false
}
