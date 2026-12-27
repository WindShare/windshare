package nativepeer

import (
	"log/slog"
	"net/netip"
	"slices"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/icepolicy"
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

// The same IP can have multiple eligible gateways. Keep the interface
// preference that produced these ports, including across warm ICE retries
// and late TCP binds. Published owner lists are immutable.
type pathAllocation struct {
	lease           *socketauthority.Lease
	admission       hostaddress.Selection
	facts           *icepolicy.FactStore
	primaryEgresses map[netip.Addr][]string
}

func (p localAddressPlan) allocation(lease *socketauthority.Lease) pathAllocation {
	return pathAllocation{lease: lease, admission: p.inputs.Selection, primaryEgresses: p.primaryEgresses}
}

func (n *NativePeerConnectivity) retainNetworkLocked(plan hostaddress.Plan, retained int) {
	current := n.addresses.inputs
	reordered := !slices.Equal(current.Primary, plan.Primary)
	if reordered {
		n.addresses = planLocalAddresses(n.generation, plan)
	} else {
		n.addresses.inputs = plan
		n.addresses.sockets.HostOnly = plan.HostOnly.IP
	}
	slog.Debug("direct_network_retained", "observation", n.lastObservation, "generation", n.generation,
		"primary_reordered", reordered, "standby_changed", current.HostOnly != plan.HostOnly, "retained_allocations", retained)
}

// A failed UDP bind creates no live dependency on its exit. It can still
// benefit from a change there, even between waves with no mapping demand.
func (n *NativePeerConnectivity) notifyRecoveryLocked(plan hostaddress.Plan, change hostaddress.Transition) {
	gains := make(map[netip.Addr]bool)
	for key, path := range n.paths {
		if path.retired || path.lease == nil || path.lease.Retired() || path.connected() ||
			!path.admission.SameAdmission(plan.Selection) {
			continue
		}
		udp, _ := path.lease.BindFailures()
		for _, failed := range udp {
			ip := failed.Address
			if len(path.primaryEgresses[ip]) == 0 {
				continue
			}
			gain, checked := gains[ip]
			if !checked {
				gain = change.GainsPrimaryExit(ip)
				gains[ip] = gain
			}
			if gain {
				slog.Debug("direct_retry_available", "session", key.session, "path", key.path,
					"generation", path.generation, "observation", n.lastObservation, "ipv6", ip.Is6())
				n.notifyLocked(key.session, path, Change{
					LocalNetworkChanged: true, NetworkGenerationID: path.generation, RetrySource: ip,
				})
				break
			}
		}
	}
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
	if path.lease == nil {
		return nil
	}
	// The ICE provider can retry a failed TCP bind after the UDP lease is installed.
	udp, tcp := path.lease.PrimaryEndpoints()
	endpoints := make([]reachability.Endpoint, 0, len(udp)+len(tcp))
	add := func(locals []netip.AddrPort, protocol reachability.Protocol) {
		for _, local := range locals {
			owners := path.primaryEgresses[local.Addr()]
			if len(owners) == 0 {
				continue
			}
			endpoint := reachability.Endpoint{Generation: path.generation, Local: local, Protocol: protocol, Egress: owners[0]}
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
