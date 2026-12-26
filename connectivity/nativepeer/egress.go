package nativepeer

import (
	"log/slog"
	"net/netip"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/reachability"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

// Socket allocation can collapse duplicate IPs, but only selected
// primaries may own mapping demands.
type localAddressPlan struct {
	inputs          hostaddress.Plan
	sockets         socketauthority.AddressPlan
	primaryEgresses map[netip.Addr][]string
}

func (n *NativePeerConnectivity) retainNetworkLocked(plan hostaddress.Plan) bool {
	current := n.addresses.inputs
	bound := n.config.Sockets.BoundHostOnly(n.generation)
	if !plan.Preserves(current, bound) {
		return false
	}
	// Unbound standbys follow the latest preference. Warm sockets, ICE
	// facts and gateway ownership still belong to the live generation.
	n.addresses.inputs = plan
	n.addresses.sockets.HostOnly = plan.HostOnly.IP
	slog.Debug("direct_network_retained", "observation", n.lastObservation, "generation", n.generation,
		"standby_changed", current.HostOnly != plan.HostOnly, "bound_host_sockets", len(bound))
	return true
}

func planLocalAddresses(generation uint64, selected hostaddress.Plan) localAddressPlan {
	egresses := make(map[netip.Addr][]string, len(selected.Primary))
	for _, candidate := range selected.Primary {
		ip := candidate.IP
		egresses[ip] = append(egresses[ip], gateway.EgressID(candidate.InterfaceIndex))
	}
	if owners := egresses[selected.HostOnly.IP]; len(owners) > 0 {
		slog.Debug("host_only_address_shared", "generation", generation, "host_interface", selected.HostOnly.InterfaceIndex, "primary_egresses", owners)
	}
	return localAddressPlan{inputs: selected, sockets: selected.SocketPlan(), primaryEgresses: egresses}
}

func (n *NativePeerConnectivity) pathEndpointsLocked(path *pathResources) []reachability.Endpoint {
	if path.lease == nil || path.lease.GenerationID() != n.generation {
		return nil
	}
	// The ICE provider can retry a failed TCP bind after the UDP lease is installed.
	udp, tcp := path.lease.PrimaryEndpoints()
	endpoints := make([]reachability.Endpoint, 0, len(udp)+len(tcp))
	add := func(locals []netip.AddrPort, protocol reachability.Protocol) {
		for _, local := range locals {
			owners := n.addresses.primaryEgresses[local.Addr()]
			if len(owners) == 0 {
				continue
			}
			endpoint := reachability.Endpoint{Generation: n.generation, Local: local, Protocol: protocol, Egress: owners[0]}
			if len(owners) > 1 {
				endpoint = selectMappingOwner(endpoint, owners, n.config.Reachability)
			}
			endpoints = append(endpoints, endpoint)
		}
	}
	add(udp, reachability.UDP)
	add(tcp, reachability.TCP)
	return endpoints
}

// Candidate order breaks ties between eligible gateways. With no applicable
// router the preferred host still owns local facts, without a mapping grant.
func selectMappingOwner(preferred reachability.Endpoint, owners []string, authority *reachability.Authority) reachability.Endpoint {
	candidate := preferred
	for _, owner := range owners {
		candidate.Egress = owner
		if authority.HasApplicableGateway(candidate) {
			return candidate
		}
	}
	return preferred
}
