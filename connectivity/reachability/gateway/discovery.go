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
	for _, route := range snapshot.Routes() {
		if !route.Gateway.IsValid() || route.Gateway.IsUnspecified() {
			continue
		}
		egress := EgressID(route.InterfaceIndex)
		server := netip.AddrPortFrom(route.Gateway, controlPort)
		gateways = append(gateways, &PCP{Server: server, Egress: egress, Observe: observe})
		if route.Gateway.Is4() {
			var controlLocal netip.Addr
			for _, address := range snapshot.Addresses() {
				if address.InterfaceIndex == route.InterfaceIndex && address.IP.Is4() {
					controlLocal = address.IP
					break
				}
			}
			gateways = append(gateways, &NATPMP{Server: server, Egress: egress}, &upnp.Auto{Gateway: route.Gateway, Egress: egress, ControlLocal: controlLocal, Observe: observe})
		}
	}
	return gateways
}
