package networkstate

import (
	"net/netip"
	"testing"
	"time"
)

func compareObservedPath(a, b State, path BoundPath) PathContinuity {
	return a.ComparePath(b, a.ObservePath(path, nil), b.ObservePath(path, nil))
}

func TestMappingRouteRequiresContinuousSourcePermission(t *testing.T) {
	local := address("192.168.1.2", 2)
	router := netip.MustParseAddr("192.168.1.1")
	primary := Route{InterfaceIndex: 2, Family: 4, Gateway: router}
	backup := Route{InterfaceIndex: 2, Family: 4, Gateway: netip.MustParseAddr("192.168.1.254"), Metric: 20}
	before := State{Addresses: []Address{local}, Routes: []Route{primary, backup}}
	after := State{Addresses: []Address{local}, Routes: []Route{primary}}
	if before.RetainsSourceGateways(after, local.IP) || !before.RetainsMappingRoute(after, local.IP, 2, router) ||
		before.RetainsMappingRoute(after, local.IP, 2, backup.Gateway) || before.RetainsMappingRoute(after, local.IP, 3, router) {
		t.Fatal("only the surviving gateway on the original adapter may retain a grant")
	}
	for _, mutate := range []func(*State){
		func(s *State) { s.ResumeSequence++ },
		func(s *State) { s.Addresses[0].AdapterID = "replacement" },
		func(s *State) { s.Routes[0].Source = netip.MustParsePrefix("192.168.1.3/32") },
		func(s *State) {
			s.Routes = append(s.Routes, Route{InterfaceIndex: 2, Family: 4, Origin: RoutePolicyUDP, Source: netip.PrefixFrom(local.IP, 32)})
		},
	} {
		changed := State{Addresses: []Address{local}, Routes: []Route{primary}}
		mutate(&changed)
		if before.RetainsMappingRoute(changed, local.IP, 2, router) {
			t.Fatal("a router address alone cannot establish mapping continuity")
		}
	}
}

func TestBoundPathRequiresContinuousAttachment(t *testing.T) {
	local := address("192.168.1.2", 2)
	local.OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
	lan := BoundPath{local.IP, netip.MustParseAddr("192.168.1.9")}
	other := BoundPath{local.IP, netip.MustParseAddr("192.168.2.9")}
	wifi := windowsRow(2, "0.0.0.0/0", "192.168.1.1", 10)
	backup := windowsRow(2, "0.0.0.0/0", "192.168.1.254", 20)
	state := func(rows ...windowsForwardRow) State {
		return normalize(windowsIPv4Table(rows...).windowsState([]Address{local}, strongHost), time.Time{})
	}
	before := state(wifi)
	moved := state(backup)
	if !before.ObservePath(lan, nil).OnLink() || before.ObservePath(other, nil).OnLink() {
		t.Fatal("only a peer inside the connected prefix can bypass the gateway")
	}
	if compareObservedPath(before, moved, lan) != PathPreserved || compareObservedPath(before, moved, other) != PathChanged {
		t.Fatal("a gateway only serves destinations beyond the connected prefix")
	}
	if compareObservedPath(before, state(wifi, backup), other) != PathPreserved {
		t.Fatal("adding a backup changed the active path")
	}
	backup.Metric = wifi.Metric
	if compareObservedPath(before, state(wifi, backup), other) != PathUnconfirmed {
		t.Fatal("cannot infer the selected hop from an equal-cost tie")
	}
	for _, mutate := range []func(*State){
		func(s *State) { s.ResumeSequence++ },
		func(s *State) { s.Addresses[0].AdapterID = "replacement" },
		func(s *State) { s.Addresses[0].OnLinkPrefix = netip.Prefix{} },
		func(s *State) { s.Addresses = nil },
	} {
		next := state(wifi)
		mutate(&next)
		if compareObservedPath(before, next, lan) != PathChanged {
			t.Fatal("a connected prefix cannot outlive its adapter")
		}
	}
	duplicate := state(wifi)
	duplicate.Addresses = append(duplicate.Addresses, address("192.168.1.2", 3))
	if duplicate.ObservePath(lan, nil).OnLink() || compareObservedPath(duplicate, duplicate, lan) != PathUnconfirmed {
		t.Fatal("ambiguous adapter identity")
	}
	policy := state(wifi)
	policy.Routes = append(policy.Routes, Route{InterfaceIndex: 2, Family: 4, Origin: RoutePolicyUDP, Source: netip.PrefixFrom(local.IP, 32)})
	if policy.ObservePath(lan, nil).OnLink() || compareObservedPath(before, policy, lan) != PathUnconfirmed {
		t.Fatal("an unobserved policy decision cannot be inferred from the main table")
	}
}

func TestConnectedPeerCannotInheritGatewaylessDefault(t *testing.T) {
	local := address("192.0.2.1", 2)
	local.OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/24")
	path := BoundPath{local.IP, netip.MustParseAddr("192.0.2.200")}
	before := State{Addresses: []Address{local}, Routes: []Route{{Family: 4, InterfaceIndex: 2}}}
	local.OnLinkPrefix = netip.MustParsePrefix("192.0.2.0/25")
	after := State{Addresses: []Address{local}, Routes: before.Routes}
	if compareObservedPath(before, after, path) != PathChanged {
		t.Fatal("a gatewayless exit did not prove the peer was still on the local link")
	}
}

func TestIPv6PathUsesSelectedHalf(t *testing.T) {
	local := address("2001:db8::2", 2)
	main := windowsRow(2, "::/0", "fe80::1", 10)
	state := func(rows ...windowsForwardRow) State {
		table := windowsTable(rows, map[windowsAdapterMetricKey]uint32{{2, 6}: 0})
		return normalize(table.windowsState([]Address{local}, strongHost), time.Time{})
	}
	before := state(main)
	after := state(main, windowsRow(2, "8000::/1", "fe80::2", 10))
	if compareObservedPath(before, after, BoundPath{local.IP, netip.MustParseAddr("2001:db8:2::1")}) != PathPreserved ||
		compareObservedPath(before, after, BoundPath{local.IP, netip.MustParseAddr("fd00::1")}) != PathChanged {
		t.Fatal("only the upper half changed")
	}
}
