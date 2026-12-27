package gateway

import (
	"net/netip"
	"strconv"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway/upnp"
)

func EgressID(index int) string { return strconv.Itoa(index) }

// A next hop for another address family proves forwarding, but cannot
// authorize a mapping for either family. DHCP-provided PCP is independent.
func mappingRouter(route networkstate.Route) bool {
	return route.Gateway.IsValid() && !route.Gateway.IsUnspecified() &&
		route.Gateway.Is4() == (route.Family == 4)
}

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
		if !mappingRouter(route) {
			continue
		}
		key := router{route.InterfaceIndex, route.Gateway}
		if seen[key] {
			continue
		}
		seen[key] = true
		sources := bindings[key]
		if sources != nil && len(sources) == 0 {
			continue
		}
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

// A consistent policy decision supersedes only its source and transport.
// Even a gatewayless policy route can establish that a protocol bypasses
// the main router. Equal-priority main alternatives retain failover.
func routerSources(routes []networkstate.Route) map[router]r.GatewaySources {
	type source struct {
		index int
		ip    netip.Addr
	}
	policy := make(map[source]r.MappingProtocols)
	for _, route := range routes {
		if route.Origin == networkstate.RouteMain {
			continue
		}
		key := source{route.InterfaceIndex, route.Source.Addr()}
		policy[key] |= policyProtocols(route.Origin)
	}
	bindings := make(map[router]r.GatewaySources)
	for _, route := range routes {
		if !route.Source.IsSingleIP() || !mappingRouter(route) {
			continue
		}
		key := router{route.InterfaceIndex, route.Gateway}
		if bindings[key] == nil {
			bindings[key] = make(r.GatewaySources)
		}
		ip := route.Source.Addr()
		allowed := policyProtocols(route.Origin)
		if route.Origin == networkstate.RouteMain {
			allowed = (r.MapUDP | r.MapTCP) &^ policy[source{key.index, ip}]
		}
		if allowed != 0 {
			bindings[key][ip] |= allowed
		}
	}
	return bindings
}

func policyProtocols(origin networkstate.RouteOrigin) r.MappingProtocols {
	switch origin {
	case networkstate.RoutePolicyUDP:
		return r.MapUDP
	case networkstate.RoutePolicyTCP:
		return r.MapTCP
	default:
		return 0
	}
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
