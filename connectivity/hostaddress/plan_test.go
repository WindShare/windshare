package hostaddress

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/socketauthority"
)

func TestPlanKeepsRouteAndAdapterEvidenceAcrossStandbyRotation(t *testing.T) {
	now := time.Unix(100, 0)
	routed := netip.MustParseAddr("2001:db8::10")
	spare := netip.MustParseAddr("2001:db8::1")
	state := networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 1, IP: routed, PreferredUntil: now.Add(time.Hour)},
			{InterfaceIndex: 1, IP: spare},
			{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")},
			{InterfaceIndex: 1, IP: netip.MustParseAddr("fe80::1%1")},
		},
		Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 6, Source: netip.PrefixFrom(routed, 128), Origin: networkstate.RoutePolicyUDP}},
	}
	observer := networkstate.Observer{}
	original, _ := observer.Observe(state, now)
	baseline := PlanFor(original)
	if len(baseline.Primary) != 1 || baseline.Primary[0].IP != routed || baseline.HostOnly.IP != spare {
		t.Fatalf("baseline: %+v", baseline.Selection)
	}
	for _, tc := range []struct {
		name   string
		change func(*networkstate.State)
		same   bool
	}{
		{"rotation plus lifetime countdown", func(*networkstate.State) {}, true},
		{"unused removed", func(s *networkstate.State) { s.Addresses[2].Deprecated = true }, true},
		{"higher ranked standby", func(s *networkstate.State) { s.Addresses[2].IP = netip.MustParseAddr("2001:db8::") }, false},
		{"primary lost", func(s *networkstate.State) { s.Addresses[0].Deprecated = true }, false},
		{"adapter replaced", func(s *networkstate.State) { s.Addresses[0].AdapterID = "replacement" }, false},
		{"standby moved", func(s *networkstate.State) { s.Addresses[1].InterfaceIndex = 2 }, false},
		{"gateway discovery source lost", func(s *networkstate.State) { s.Addresses[3].Deprecated = true }, false},
		{"same candidates new gateway", func(s *networkstate.State) { s.Routes[0].Gateway = netip.MustParseAddr("fe80::2%1") }, false},
		{"resume", func(s *networkstate.State) { s.ResumeSequence++ }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := state
			next.Addresses = slices.Clone(state.Addresses)
			next.Routes = slices.Clone(state.Routes)
			next.Addresses[0].PreferredUntil = now.Add(59 * time.Minute)
			next.Addresses[2].IP = netip.MustParseAddr("2001:db8::3")
			tc.change(&next)
			snapshot, _ := observer.Observe(next, now.Add(time.Second))
			plan := PlanFor(snapshot)
			if plan.Equivalent(baseline) != tc.same {
				t.Fatalf("unexpected equivalence for %+v", plan)
			}
		})
	}
}

func TestOnLinkEvidenceIncludesHostOnlyAdapters(t *testing.T) {
	path := networkstate.BoundPath{Source: netip.MustParseAddr("2001:db8::1"), Destination: netip.MustParseAddr("2001:db8::2")}
	local := networkstate.Address{InterfaceIndex: 1, IP: path.Source, OnLinkPrefix: netip.MustParsePrefix("2001:db8::/64")}
	state := networkstate.State{Addresses: []networkstate.Address{local}}
	var observer networkstate.Observer
	observe := func() Plan {
		snapshot, _ := observer.Observe(state, time.Unix(100, 0))
		return PlanFor(snapshot)
	}
	if !observe().ObservePath(path, nil).OnLink() {
		t.Fatal("a connected prefix does not require public discovery")
	}
	local.InterfaceIndex = 2
	state.Addresses = append(state.Addresses, local)
	state.Routes = []networkstate.Route{{InterfaceIndex: 2, Family: 6}}
	if observe().ObservePath(path, nil).OnLink() {
		t.Fatal("a single public exit cannot disambiguate two adapters sharing the source")
	}
}

func TestPlanIgnoresStandbyWhenPrimaryAddressesFillBudget(t *testing.T) {
	state := networkstate.State{Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 4}}}
	for i := range socketauthority.MaxAddressesPerPath {
		state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)})})
	}
	observer := networkstate.Observer{}
	now := time.Unix(100, 0)
	original, _ := observer.Observe(state, now)
	state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
	extra, _ := observer.Observe(state, now)
	if !PlanFor(original).Equivalent(PlanFor(extra)) {
		t.Fatal("unused standby displaced a full primary plan")
	}
}

func TestPlanDistinguishesPrimaryRankFromInterfaceMembership(t *testing.T) {
	ip := netip.MustParseAddr("192.168.1.2")
	// Independent policy lookups allow the shared IP to change rank without
	// changing either interface's forwarding or mapping evidence.
	plan := func(interfaces ...int) Plan {
		var state networkstate.State
		for rank, index := range interfaces {
			state.Addresses = append(state.Addresses, networkstate.Address{IP: ip, InterfaceIndex: index})
			state.Routes = append(state.Routes, networkstate.Route{
				Family: 4, InterfaceIndex: index, Source: netip.PrefixFrom(ip, ip.BitLen()),
				Origin: networkstate.RoutePolicyUDP, Metric: uint32(rank),
			})
		}
		var observer networkstate.Observer
		snapshot, _ := observer.Observe(state, time.Unix(100, 0))
		return PlanFor(snapshot)
	}
	previous := plan(1, 2)
	reordered := plan(2, 1)
	if tr := reordered.TransitionFrom(previous); reordered.Equivalent(previous) || !tr.SameAdmission || !tr.PreservesPrimary(ip) {
		t.Fatal("new allocation should change order without losing the existing bindings")
	}
	for _, next := range []Plan{plan(1), plan(1, 1), plan(2, 3)} {
		if tr := next.TransitionFrom(previous); tr.SameAdmission || tr.PreservesPrimary(ip) {
			t.Fatalf("matching socket IP hid a change of interface: %v", next.Primary)
		}
	}
}

func TestTransitionChecksSourceAndAdapterWithinOneFamily(t *testing.T) {
	first := netip.MustParseAddr("2001:db8:1::1")
	second := netip.MustParseAddr("2001:db8:2::1")
	state := networkstate.State{
		Addresses: []networkstate.Address{{IP: first, InterfaceIndex: 1}, {IP: second, InterfaceIndex: 2}},
		Routes: []networkstate.Route{
			{InterfaceIndex: 1, Family: 6, Source: netip.PrefixFrom(first, 128), Gateway: netip.MustParseAddr("fe80::1%1")},
			{InterfaceIndex: 2, Family: 6, Source: netip.PrefixFrom(second, 128), Gateway: netip.MustParseAddr("fe80::1%2")},
		},
	}
	var observer networkstate.Observer
	observe := func() Plan {
		snapshot, _ := observer.Observe(state, time.Now())
		return PlanFor(snapshot)
	}
	base := observe()
	state.Routes[1].Gateway = netip.MustParseAddr("fe80::2%2")
	changed := observe()
	if tr := changed.TransitionFrom(base); !tr.PreservesPrimary(first) || tr.PreservesPrimary(second) {
		t.Fatal("a gateway change must apply only to the affected source")
	}
	state.Addresses[0].AdapterID = "new-adapter"
	if tr := observe().TransitionFrom(changed); tr.PreservesPrimary(first) || !tr.PreservesPrimary(second) {
		t.Fatal("adapter replacement was not isolated to its own address")
	}
}

func TestHostOnlyBindingSurvivesNewPrimaryUntilResume(t *testing.T) {
	lan := netip.MustParseAddr("2001:db8::1")
	state := networkstate.State{Addresses: []networkstate.Address{{IP: lan, InterfaceIndex: 1}}}
	var observer networkstate.Observer
	one, _ := observer.Observe(state, time.Now())
	state.Addresses = append(state.Addresses, networkstate.Address{IP: netip.MustParseAddr("192.0.2.1"), InterfaceIndex: 1})
	two, _ := observer.Observe(state, time.Now())
	if tr := PlanFor(two).TransitionFrom(PlanFor(one)); tr.SameAdmission || !tr.PreservesHostOnly(lan) {
		t.Fatal("new admission cost must not invalidate an existing LAN bind")
	}
	state.Routes = []networkstate.Route{{InterfaceIndex: 1, Family: 6}}
	routed, _ := observer.Observe(state, time.Now())
	if tr := PlanFor(routed).TransitionFrom(PlanFor(two)); tr.SameAdmission || !tr.PreservesHostOnly(lan) {
		t.Fatal("the same adapter gained a route without losing its host-only binding")
	}
	state.Addresses[0].AdapterID = "replacement"
	replaced, _ := observer.Observe(state, time.Now())
	if tr := PlanFor(replaced).TransitionFrom(PlanFor(routed)); tr.PreservesHostOnly(lan) {
		t.Fatal("adapter replacement must invalidate an older host-only binding even after promotion")
	}
	state.ResumeSequence++
	resumed, _ := observer.Observe(state, time.Now())
	if tr := PlanFor(resumed).TransitionFrom(PlanFor(replaced)); tr.PreservesHostOnly(lan) || tr.PreservesPrimary(state.Addresses[1].IP) {
		t.Fatal("resume must revalidate all sockets")
	}
}

func TestIPv4TunnelKeepsIndependentLANStandby(t *testing.T) {
	lan := netip.MustParseAddr("2001:db8:10::2")
	vpn := netip.MustParseAddr("2001:db8:2::2")
	state := networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 2, IP: netip.MustParseAddr("192.168.1.2")},
			{InterfaceIndex: 3, Class: networkstate.ClassVPN, IP: netip.MustParseAddr("10.8.0.2")},
			{InterfaceIndex: 3, Class: networkstate.ClassVPN, IP: vpn},
			{InterfaceIndex: 4, Class: networkstate.ClassUnknown, IP: lan},
		},
		Routes: []networkstate.Route{{InterfaceIndex: 2, Family: 4}},
	}
	var observer networkstate.Observer
	check := func(wantVPNPrimary bool) {
		t.Helper()
		snap, _ := observer.Observe(state, time.Now())
		plan := PlanFor(snap).SocketPlan()
		if plan.HostOnly != lan || slices.Contains(plan.Primary, vpn) != wantVPNPrimary {
			t.Fatalf("routes %v: plan %+v", snap.Routes(), plan)
		}
	}
	check(false)
	state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 3, Family: 4})
	check(false)
	state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: 3, Family: 6})
	check(true)
}
