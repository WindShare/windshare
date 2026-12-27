package hostaddress

import (
	"cmp"
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/networkstate"
)

func (routes routePreferenceIndex) hostOnly(c Candidate) bool {
	_, routed := routes.byAddress[c]
	return !routed && networkstate.IsGlobalIPv6(c.IP)
}

// A global IPv6 address can reach an on-link peer even if no sampled
// Internet route uses it. One spare socket per path preserves this chance
// without multiplying work for rotating addresses or container networks.
func takeHostOnly(
	groups map[addressBucketKey][]netip.Addr,
	classes map[addressBucketKey]int,
	routes routePreferenceIndex,
) (Candidate, addressTier) {
	var best Candidate
	var bestTier addressTier
	for key, ips := range groups {
		if !key.v6 {
			continue
		}
		// There is only one IPv6 standby. An IPv4 exit on a tunnel is
		// no evidence that its IPv6 peers are closer than a local LAN.
		_, routed6 := routes.byFamily[key]
		_, routed4 := routes.byFamily[addressBucketKey{index: key.index}]
		uplink := routed6 || (routed4 && classes[key] != interfaceClassVPN)
		tier := bucketTier(classes[key], false, uplink)
		kept := slices.DeleteFunc(ips, func(ip netip.Addr) bool {
			c := Candidate{IP: ip, InterfaceIndex: key.index}
			if !routes.hostOnly(c) {
				return false
			}
			if !best.IP.IsValid() || cmp.Or(cmp.Compare(tier, bestTier), cmp.Compare(key.index, best.InterfaceIndex), ip.Compare(best.IP)) < 0 {
				best, bestTier = c, tier
			}
			return true
		})
		if len(kept) == 0 {
			delete(groups, key)
		} else {
			groups[key] = kept
		}
	}
	return best, bestTier
}
