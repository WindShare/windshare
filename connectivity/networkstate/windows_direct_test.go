package networkstate_test

import (
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/hostaddress"
	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
	"github.com/windshare/windshare/internal/testloopback"
)

func TestWindowsSelectedNeighborAcrossGatewayChange(t *testing.T) {
	peer := netip.MustParseAddr("192.168.1.3")
	router := netip.MustParseAddr("192.168.1.253")
	for _, tc := range []struct {
		name           string
		oldHop, newHop netip.Addr
		newInterface   int
		failAt         int
		keep           bool
	}{
		{name: "unaffected neighbor", keep: true},
		{name: "new host route", newHop: router},
		{name: "redirect through another adapter", newInterface: 3},
		{name: "withdrawn host route", oldHop: router},
		{name: "stable host route", oldHop: router, newHop: router, keep: true},
		{name: "unknown original route", failAt: 1},
		{name: "unknown current route", failAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := networkstate.WindowsWiFiRoutes("", "")
			state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
			src := state.Addresses[0]
			var calls int
			source := &routeSource{state: state}
			source.lookup = func(path networkstate.BoundPath) (int, netip.Addr, error) {
				calls++
				if path.Source != src.IP || path.Destination != peer {
					t.Fatalf("lookup on wrong path: %+v", path)
				}
				if calls == tc.failAt {
					return 0, netip.Addr{}, errors.New("route unavailable")
				}
				if calls == 1 {
					return src.InterfaceIndex, tc.oldHop, nil
				}
				if tc.newInterface != 0 {
					return tc.newInterface, tc.newHop, nil
				}
				return src.InterfaceIndex, tc.newHop, nil
			}
			f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
			f.selectPeer(peer.String())
			f.settle(t, state)
			state.Routes[0].Metric++
			f.settle(t, state)
			if calls != 1 {
				t.Fatalf("ordinary polling or a rank change repeated the selection lookup: %d", calls)
			}
			state.Routes[0].Gateway = netip.MustParseAddr("192.168.1.254")
			f.checkRedirect(t, state, tc.keep)
			wantCalls := 2
			if tc.failAt == 1 {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("lookups=%d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestWindowsHostOnlyRechecksPeerOnEachPrefixChange(t *testing.T) {
	local := networkstate.Address{IP: netip.MustParseAddr("2001:db8::1"), InterfaceIndex: 1, OnLinkPrefix: netip.MustParsePrefix("2001:db8::/64")}
	state := networkstate.State{Addresses: []networkstate.Address{local}}
	var hop netip.Addr
	var calls int
	source := &routeSource{state: state, lookup: func(networkstate.BoundPath) (int, netip.Addr, error) {
		calls++
		return local.InterfaceIndex, hop, nil
	}}
	f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
	f.selectPeer("2001:db8::3")
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("2001:db8::/65")
	f.checkPathChange(t, state, true)
	f.settle(t, state)
	if calls != 2 {
		t.Fatalf("expected only selection and one settled recheck, got %d lookups", calls)
	}
	// The peer still shares the prefix but a more specific route now wins.
	hop = netip.MustParseAddr("fe80::1%1")
	state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("2001:db8::/66")
	f.checkPathChange(t, state, false)
	if calls != 3 {
		t.Fatalf("expected another lookup after the second edit, got %d", calls)
	}
}

func TestWindowsDirectUsesCurrentDestination(t *testing.T) {
	const router = "192.168.1.254"
	for _, tc := range []struct {
		name, remote, lower, upper string
		keep                       bool
	}{
		{"LAN outside redirect", "192.168.1.3", router, "", true},
		{"public outside redirect", "203.0.113.5", router, "", true},
		{"opposite half", "8.8.8.8", "", router, true},
		{"selected half changed", "8.8.8.8", router, "", false},
		{"unknown destination", "host.local", router, "", false},
		{"inconsistent family", "2001:db8::5", router, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture(t, networkstate.WindowsWiFiRoutes("", ""))
			f.selectPeer("192.168.1.3")
			f.selectPeer(tc.remote)
			f.checkRedirect(t, networkstate.WindowsWiFiRoutes(tc.lower, tc.upper), tc.keep)
		})
	}
}

func TestWindowsProxyRedirectKeepsAdmittedWiFi(t *testing.T) {
	off, _, on, adjusted := networkstate.WindowsTunnelTransitions(netip.MustParseAddr("198.18.0.1"))
	f := newDirectFixture(t, off)
	claim := f.lease.ActiveClaim()
	if got := f.lease.PrimaryAddresses(); claim == nil || !slices.Equal(got, []netip.Addr{netip.MustParseAddr("192.168.1.2")}) {
		t.Fatalf("expected a Wi-Fi-only provider, got %v", got)
	}
	for _, tc := range []struct {
		state    networkstate.State
		redirect bool
	}{{on, true}, {adjusted, false}, {off, true}} {
		before := f.monitor.Current()
		after := f.settle(t, tc.state)
		if before.GenerationID() == after.GenerationID() ||
			(before.EgressGenerationID() != after.EgressGenerationID()) != tc.redirect {
			t.Fatalf("incorrect egress transition %d -> %d", before.EgressGenerationID(), after.EgressGenerationID())
		}
		if f.lease.Retired() || f.lease.ActiveClaim() != claim {
			t.Fatal("a proxy change revoked an unrelated Wi-Fi provider")
		}
		select {
		case change := <-f.changes:
			t.Fatalf("unexpected direct recovery: %+v", change)
		default:
		}
	}
}

func TestWindowsPeerRouteAcrossTunnelChange(t *testing.T) {
	router := netip.MustParseAddr("192.168.1.253")
	for _, tc := range []struct {
		name           string
		disable        bool
		oldHop, newHop netip.Addr
		failAt         int
		keep           bool
	}{
		{name: "unaffected neighbor", keep: true},
		{name: "host route added", newHop: router},
		{name: "stable host route after withdrawal", disable: true, oldHop: router, newHop: router, keep: true},
		{name: "original route unknown", failAt: 1},
		{name: "peer unreachable after withdrawal", disable: true, oldHop: router, failAt: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			off, _, on, _ := networkstate.WindowsTunnelTransitions(netip.MustParseAddr("10.8.0.2"))
			off.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
			on.Addresses[0].OnLinkPrefix = off.Addresses[0].OnLinkPrefix
			off.Addresses = off.Addresses[:1]
			before, after := off, on
			if tc.disable {
				before, after = on, off
			}
			calls := 0
			source := &routeSource{state: before, lookup: func(networkstate.BoundPath) (int, netip.Addr, error) {
				calls++
				if calls == tc.failAt {
					return 0, netip.Addr{}, errors.New("route unavailable")
				}
				if calls == 1 {
					return 2, tc.oldHop, nil
				}
				return 2, tc.newHop, nil
			}}
			f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
			if !tc.disable && len(f.lease.Endpoints()) != 1 {
				t.Fatal("expected only Wi-Fi bound before tunnel activation")
			}
			f.selectPeer("192.168.1.3")
			f.checkRedirect(t, after, tc.keep)
			want := 2
			if tc.failAt == 1 {
				want = 1
			}
			if calls != want {
				t.Fatalf("lookups=%d, want %d", calls, want)
			}
		})
	}
}

func TestWindowsSelectedHostAcrossIsolatedLinkChange(t *testing.T) {
	for _, tc := range []struct {
		remote, class string
		redirect      bool
		wantSamples   int
	}{
		{"192.168.1.3", networkstate.ClassVirtual, false, 3},
		{"browser.local", networkstate.ClassVirtual, false, 0},
		{"192.168.1.3", networkstate.ClassEthernet, false, 3},
		{"192.168.1.3", networkstate.ClassEthernet, true, 2},
	} {
		name := tc.class + "/" + tc.remote
		if tc.redirect {
			name += "/redirect"
		}
		t.Run(name, func(t *testing.T) {
			state := networkstate.WindowsWiFiRoutes("", "")
			state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
			calls := 0
			source := &routeSource{state: state, lookup: func(p networkstate.BoundPath) (int, netip.Addr, error) {
				calls++
				if p.Destination != netip.MustParseAddr("192.168.1.3") {
					t.Fatalf("unexpected destination: %v", p)
				}
				if tc.redirect && calls > 1 {
					return 9, netip.Addr{}, nil
				}
				return 2, netip.Addr{}, nil
			}}
			f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
			f.selectPeer(tc.remote)
			withSwitch := state
			withSwitch.Addresses = append(slices.Clone(state.Addresses), networkstate.Address{
				Class: tc.class, InterfaceIndex: 9, IP: netip.MustParseAddr("172.23.0.1"),
				OnLinkPrefix: netip.MustParsePrefix("172.23.0.0/20"),
			})
			f.checkPathChange(t, withSwitch, !tc.redirect)
			if !tc.redirect {
				f.checkPathChange(t, state, true)
			}
			if calls != tc.wantSamples {
				t.Fatalf("unexpected number of route samples: %d", calls)
			}
		})
	}
}

func TestWindowsUnresolvedHostRecoversOnPossibleRedirect(t *testing.T) {
	for _, tc := range []struct {
		name, class, address, network string
	}{
		{"VPN without default", networkstate.ClassVPN, "10.8.0.2", "10.8.0.0/24"},
		{"overlapping virtual LAN", networkstate.ClassVirtual, "192.168.1.129", "192.168.1.128/25"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := networkstate.WindowsWiFiRoutes("", "")
			state.Addresses[0].OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
			source := &routeSource{state: state, lookup: func(networkstate.BoundPath) (int, netip.Addr, error) {
				t.Fatal("a name alone cannot supply a route baseline")
				return 0, netip.Addr{}, nil
			}}
			f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
			f.selectPeer("browser.local")
			state.Addresses = append(state.Addresses, networkstate.Address{
				Class: tc.class, InterfaceIndex: 9, IP: netip.MustParseAddr(tc.address),
				OnLinkPrefix: netip.MustParsePrefix(tc.network),
			})
			f.checkPathChange(t, state, false)
		})
	}
}

func TestWindowsRedirectRecoversOnlyAffectedReceiver(t *testing.T) {
	// A proxy can redirect unbound traffic without changing any ICE socket.
	off, _, on, ranked := networkstate.WindowsTunnelTransitions(netip.MustParseAddr("198.18.0.1"))
	peer := netip.MustParseAddr("203.0.113.3")
	var redirect bool
	calls := 0
	source := &routeSource{state: off, lookup: func(path networkstate.BoundPath) (int, netip.Addr, error) {
		calls++
		if redirect && path.Destination == peer {
			return 2, netip.MustParseAddr("192.168.1.253"), nil
		}
		return 2, netip.MustParseAddr("192.168.1.1"), nil
	}}
	f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
	f.selectPeer(peer.String())
	affected := f.lease
	other := f.request
	other.ProtocolSessionID[0]++
	healthy := f.admit(t, other)
	f.selectPeer("203.0.113.4")
	owner := f.lease.ActiveClaim()
	if owner == nil || len(affected.Endpoints()) != 1 || len(f.lease.Endpoints()) != 1 {
		t.Fatal("expected two active Wi-Fi-only receivers")
	}
	redirect = true
	f.settle(t, on)
	if !affected.Retired() || calls != 4 {
		t.Fatalf("expected both receivers checked and the redirected path retired, calls=%d", calls)
	}
	select {
	case c := <-f.changes:
		if !c.ReplacesNetwork() {
			t.Fatal(c)
		}
	default:
		t.Fatal("missing recovery for the redirected receiver")
	}
	f.settle(t, on)
	f.settle(t, ranked)
	ranked.Addresses = append(slices.Clone(ranked.Addresses), networkstate.Address{
		IP: netip.MustParseAddr("2001:db8::1"), InterfaceIndex: 4,
	})
	f.settle(t, ranked)
	if f.lease.ActiveClaim() != owner || calls != 4 {
		t.Fatalf("expected two selections and two checks on redirect only, calls=%d", calls)
	}
	select {
	case c := <-healthy:
		t.Fatalf("unaffected receiver interrupted: %+v", c)
	default:
	}
}

func TestWindowsRouteRecheckFollowsICESelection(t *testing.T) {
	off, _, on, _ := networkstate.WindowsTunnelTransitions(netip.MustParseAddr("198.18.0.1"))
	first := netip.MustParseAddr("203.0.113.3")
	router := netip.MustParseAddr("192.168.1.1")
	redirect := netip.MustParseAddr("192.168.1.253")
	var reselect func()
	source := &routeSource{state: off, lookup: func(path networkstate.BoundPath) (int, netip.Addr, error) {
		if path.Destination == first && reselect != nil {
			// ICE switches peers while the old destination query is outside the lock.
			reselect()
			return 2, redirect, nil
		}
		return 2, router, nil
	}}
	f := newDirectFromSource(t, source, testloopback.ListenPacketAs)
	f.selectPeer(first.String())
	reselect = func() { f.selectPeer("203.0.113.4") }
	f.checkRedirect(t, on, true)
	router = redirect
	f.checkRedirect(t, off, false)
}

func TestWindowsRedirectWhileBothInterfacesAreBound(t *testing.T) {
	lan, vpn := netip.MustParseAddr("192.168.1.2"), netip.MustParseAddr("10.8.0.2")
	off, partial, on, _ := networkstate.WindowsTunnelTransitions(vpn)
	for _, tc := range []struct {
		name          string
		before, after networkstate.State
		selected      netip.Addr
	}{
		{"enable tunnel", off, on, lan},
		{"disable tunnel", on, off, lan},
		{"one half", off, partial, lan},
		{"selected tunnel changed", on, off, vpn},
		{"no pair evidence", off, on, netip.Addr{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture(t, tc.before)
			claim := f.lease.ActiveClaim()
			udp, tcp := f.lease.PrimaryEndpoints()
			if len(udp) != 2 || len(tcp) != 2 || udp[0].Addr() != lan || udp[1].Addr() != vpn {
				t.Fatalf("expected both adapters, got UDP %v TCP %v", udp, tcp)
			}
			for _, local := range udp {
				if local.Addr() == tc.selected {
					f.observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
						LocalAddress: local.Addr().String(), LocalPort: local.Port(), Protocol: "udp",
					}})
				}
			}
			before := f.monitor.Current()
			after := f.settle(t, tc.after)
			if before.EgressGenerationID() == after.EgressGenerationID() {
				t.Fatal("new traffic missed the redirect")
			}
			if tc.selected != lan {
				if !f.lease.Retired() {
					t.Fatal("kept an allocation without a confirmed surviving pair")
				}
				select {
				case c := <-f.changes:
					if !c.ReplacesNetwork() {
						t.Fatal(c)
					}
				default:
					t.Fatal("lost recovery notification")
				}
				return
			}
			keptUDP, keptTCP := f.lease.PrimaryEndpoints()
			if f.lease.ActiveClaim() != claim || !slices.Equal(keptUDP, udp[:1]) || !slices.Equal(keptTCP, tcp[:1]) {
				t.Fatalf("only Wi-Fi should survive, got UDP %v TCP %v", keptUDP, keptTCP)
			}
			select {
			case c := <-f.changes:
				t.Fatalf("unrelated redirect triggered recovery: %+v", c)
			default:
			}
		})
	}
}

func TestWindowsShadowedGatewayDoesNotAuthorizeMapping(t *testing.T) {
	withDefault, withoutDefault := networkstate.WindowsShadowedGateway()
	var observer networkstate.Observer
	snap, _ := observer.Observe(withDefault, time.Now())
	if _, changed := observer.Observe(withoutDefault, time.Now()); changed {
		t.Fatal("removing a fully covered default triggered a network change")
	}
	var routers []netip.Addr
	for _, client := range gateway.Defaults(snap, nil) {
		if pcp, ok := client.(*gateway.PCP); ok {
			routers = append(routers, pcp.Server.Addr())
		}
	}
	if !slices.Equal(routers, []netip.Addr{netip.MustParseAddr("10.8.0.1")}) {
		t.Fatalf("unexpected PCP routers: %v", routers)
	}
}

func TestSplitBackupDoesNotDemotePublicICE(t *testing.T) {
	original, backup, repriced := networkstate.WindowsSplitWithBackup()
	var observer networkstate.Observer
	observe := func(state networkstate.State) (hostaddress.Plan, []networkstate.Route) {
		snap, _ := observer.Observe(state, time.Now())
		return hostaddress.PlanFor(snap), snap.Routes()
	}
	before, initial := observe(original)
	after, grants := observe(backup)
	change := after.TransitionFrom(before)
	if !change.SameForwarding || !change.SameAdmission || len(before.Primary) != 2 ||
		before.Primary[0].InterfaceIndex != 2 || !slices.Equal(before.Primary, after.Primary) {
		t.Fatalf("unused backup changed ICE preference: %v -> %v", before.Primary, after.Primary)
	}
	if len(initial) != 1 || len(grants) != 2 || grants[0] != initial[0] ||
		grants[1].Gateway != netip.MustParseAddr("192.168.1.254") || grants[1].Metric != 200 {
		t.Fatalf("only the complete backup should gain a mapping grant: %v -> %v", initial, grants)
	}
	next, unchanged := observe(repriced)
	if !slices.Equal(unchanged, grants) || len(next.Primary) != 2 || next.Primary[0].InterfaceIndex != 3 {
		t.Fatalf("higher cost on the active upper half should demote the link: %v, grants %v", next.Primary, unchanged)
	}
}

func TestSplitGatewaysAllowPublicICEWithoutMapping(t *testing.T) {
	var observer networkstate.Observer
	for i, ip := range []string{"2001:db8:2::1", "2001:db8:2::2"} {
		snap, _ := observer.Observe(networkstate.WindowsSplitGateways(ip), time.Now())
		plan := hostaddress.PlanFor(snap)
		if len(plan.Primary) != 1 || plan.Primary[0].IP.String() != ip || plan.HostOnly.IP.IsValid() ||
			snap.EgressGenerationID() != uint64(i+1) {
			t.Fatalf("routed IPv6 not eligible for public discovery: %+v, generation %d", plan.Selection, snap.EgressGenerationID())
		}
		if routers := gateway.Defaults(snap, nil); len(routers) != 0 {
			t.Fatalf("no individual router covers this source: %v", routers)
		}
	}
}

func TestAdmittedIPv6PathOutlivesPublicDiscovery(t *testing.T) {
	ordinary, split, lowerOnly, localOnly := networkstate.WindowsIPv6Withdrawal()
	const neighbor = "2001:db8:2::10"
	for _, tc := range []struct {
		name, peer          string
		before, after, lost networkstate.State
	}{
		{"LAN loses default", neighbor, ordinary, localOnly, networkstate.State{}},
		{"LAN loses split coverage", neighbor, split, lowerOnly, networkstate.State{}},
		{"LAN loses both halves", neighbor, split, localOnly, networkstate.State{}},
		{"remote keeps its half until withdrawal", "2001:db8:99::10", split, lowerOnly, localOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture(t, tc.before)
			claim, ports := f.lease.ActiveClaim(), f.lease.Endpoints()
			if claim == nil || len(ports) != 1 || f.lease.HostOnly().IsValid() {
				t.Fatal("expected one routed IPv6 socket")
			}
			f.selectPeer(tc.peer)
			after := f.settle(t, tc.after)
			if plan := hostaddress.PlanFor(after); len(plan.Primary) != 0 || plan.HostOnly.IP != ports[0].Addr() {
				t.Fatalf("fresh connections must use the LAN standby: %+v", plan.Selection)
			}
			if f.lease.ActiveClaim() != claim || !slices.Equal(f.lease.Endpoints(), ports) {
				t.Fatal("loss of public discovery interrupted a confirmed path")
			}
			// A second standby changes the host observation, but adds no exit
			// and must not reallocate a path already limited to its owner.
			generation := f.native.NetworkGeneration()
			spare := tc.after
			spare.Addresses = append(slices.Clone(spare.Addresses), networkstate.Address{
				IP: netip.MustParseAddr("2001:db8:3::1"), InterfaceIndex: 3,
			})
			f.settle(t, spare)
			if f.native.NetworkGeneration() != generation || f.lease.ActiveClaim() != claim {
				t.Fatal("unrelated standby disrupted a retained path or its admission plan")
			}
			select {
			case change := <-f.changes:
				t.Fatalf("unexpected recovery: %+v", change)
			default:
			}

			// The original primary is now absent from both public plans. Its
			// actual source and selected destination still need revalidation.
			f.settle(t, tc.lost)
			if !f.lease.Retired() {
				t.Fatal("the selected path outlived its source or route")
			}
			select {
			case change := <-f.changes:
				if !change.ReplacesNetwork() {
					t.Fatal(change)
				}
			default:
				t.Fatal("missing recovery for the lost path")
			}
		})
	}
}
