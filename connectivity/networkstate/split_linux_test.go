//go:build linux

package networkstate

import (
	"encoding/binary"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLinuxSplitEgressTransitions(t *testing.T) {
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}, 4: {Index: 4}}
	addrs := []Address{address("192.168.1.2", 2), address("10.8.0.2", 3), address("10.9.0.2", 4)}
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	route := func(index uint32, dst string, metric uint32) syscall.NetlinkMessage {
		oif := testNetlinkAttrUint32(unix.RTA_OIF, index)
		prio := testNetlinkAttrUint32(unix.RTA_PRIORITY, metric)
		if dst == "" {
			return testNetlinkRouteMessage(unix.AF_INET, oif, prio)
		}
		return testNetlinkSplitRouteMessage(unix.AF_INET, dst, main, oif, prio)
	}
	physical := route(2, "", 100)
	tunnel := route(3, "", 200)
	lower := route(3, "0.0.0.0", 200)
	upper := route(3, "128.0.0.0", 200)
	competitor := route(2, "0.0.0.0", 20)
	preferred := route(3, "", 50)
	for _, tc := range []struct {
		name          string
		before, after []syscall.NetlinkMessage
		change        bool
	}{
		{
			"preferred default takes back a previously redirected half",
			[]syscall.NetlinkMessage{physical, preferred, competitor},
			[]syscall.NetlinkMessage{physical, preferred, competitor, route(3, "0.0.0.0", 10), upper}, true,
		},
		{
			"winning half moves between two unpaired competitors",
			[]syscall.NetlinkMessage{physical, lower, upper, competitor},
			[]syscall.NetlinkMessage{physical, lower, upper, competitor, route(4, "0.0.0.0", 10)}, true,
		},
		{
			"default joins a competing half at equal cost",
			[]syscall.NetlinkMessage{physical, lower, upper},
			[]syscall.NetlinkMessage{physical, lower, upper, route(2, "0.0.0.0", 200)}, true,
		},
		{
			"overlapping competitors remain stable across dump order",
			[]syscall.NetlinkMessage{physical, lower, upper, competitor, route(4, "0.0.0.0", 20)},
			[]syscall.NetlinkMessage{route(4, "0.0.0.0", 20), upper, competitor, physical, lower}, false,
		},
		{
			"same metric on a backup default takes over both halves",
			[]syscall.NetlinkMessage{physical, tunnel},
			[]syscall.NetlinkMessage{physical, tunnel, lower, upper}, true,
		},
		{
			"losing half leaves a redundant redirect unchanged",
			[]syscall.NetlinkMessage{physical, route(3, "", 50), lower, upper},
			[]syscall.NetlinkMessage{physical, route(3, "", 50), lower, upper, route(2, "0.0.0.0", 300)}, false,
		},
		{
			"redirect breaks a tie between ordinary exits",
			[]syscall.NetlinkMessage{physical, route(3, "", 100)},
			[]syscall.NetlinkMessage{physical, route(3, "", 100), lower, upper}, true,
		},
		{
			"lower half changes winner while upper metric stays larger",
			[]syscall.NetlinkMessage{physical, competitor, route(3, "0.0.0.0", 10), upper},
			[]syscall.NetlinkMessage{physical, competitor, route(3, "0.0.0.0", 30), upper}, true,
		},
		{
			"competing half changes winner without changing the pair",
			[]syscall.NetlinkMessage{physical, competitor, lower, upper},
			[]syscall.NetlinkMessage{physical, route(2, "0.0.0.0", 300), lower, upper}, true,
		},
		{
			"another link shares the best upper half",
			[]syscall.NetlinkMessage{physical, lower, upper},
			[]syscall.NetlinkMessage{physical, lower, upper, route(2, "128.0.0.0", 200)}, true,
		},
		{
			"worse competing half does not change the exit",
			[]syscall.NetlinkMessage{physical, lower, upper},
			[]syscall.NetlinkMessage{physical, route(2, "128.0.0.0", 300), lower, upper}, false,
		},
		{
			"worse duplicate and dump order do not replace live sockets",
			[]syscall.NetlinkMessage{physical, lower, upper},
			[]syscall.NetlinkMessage{upper, route(3, "0.0.0.0", 400), lower, lower, physical}, false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observer Observer
			observe := func(messages []syscall.NetlinkMessage) Snapshot {
				t.Helper()
				state, err := linuxNetworkState(t.Context(), messages, active, addrs, nil)
				if err != nil {
					t.Fatal(err)
				}
				snap, _ := observer.Observe(state, time.Now())
				if len(snap.Routes()) != 2 {
					t.Fatalf("expected one candidate per interface, got %+v", snap.Routes())
				}
				return snap
			}
			a, b := observe(tc.before), observe(tc.after)
			if (a.GenerationID() != b.GenerationID()) != tc.change ||
				(a.EgressGenerationID() != b.EgressGenerationID()) != tc.change ||
				a.State().Equivalent(b.State()) == tc.change || a.State().SameNetwork(b.State()) == tc.change {
				t.Fatalf("want change=%t: before=%+v after=%+v", tc.change, a.State(), b.State())
			}
			if c := observe(tc.before); !a.State().Equivalent(c.State()) || (c.GenerationID() != b.GenerationID()) != tc.change {
				t.Fatalf("reverse transition did not restore the previous exit: %+v", c.Routes())
			}
		})
	}
}

func TestLinuxSplitCostChangesRefreshRankingWithoutReplacingEgress(t *testing.T) {
	var observer Observer
	observe := func(cost uint32) Snapshot {
		t.Helper()
		half := func(dst string, metric uint32) syscall.NetlinkMessage {
			return testNetlinkSplitRouteMessage(unix.AF_INET, dst, testRouteOpts{table: unix.RT_TABLE_MAIN},
				testNetlinkAttrUint32(unix.RTA_OIF, 3), testNetlinkAttrUint32(unix.RTA_PRIORITY, metric))
		}
		messages := []syscall.NetlinkMessage{
			testNetlinkRouteMessage(unix.AF_INET, testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrUint32(unix.RTA_PRIORITY, 100)),
			half("0.0.0.0", 20), half("128.0.0.0", cost),
		}
		state, err := linuxNetworkState(t.Context(), messages, map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}},
			[]Address{address("192.168.1.2", 2), address("10.8.0.2", 3)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	a := observe(20)
	for _, cost := range []uint32{40, 100, 120} {
		b := observe(cost)
		if a.GenerationID() == b.GenerationID() || a.EgressGenerationID() != b.EgressGenerationID() ||
			!a.State().SameNetwork(b.State()) || !slices.ContainsFunc(b.Routes(), func(r Route) bool {
			return r.InterfaceIndex == 3 && r.Metric == cost
		}) {
			t.Fatalf("cost should refresh the snapshot only: %+v -> %+v", a, b)
		}
		a = b
	}
}

func testLinuxIPv4Pair(index, cost uint32) []syscall.NetlinkMessage {
	var pair []syscall.NetlinkMessage
	for _, dst := range []string{"0.0.0.0", "128.0.0.0"} {
		pair = append(pair, testNetlinkSplitRouteMessage(unix.AF_INET, dst, testRouteOpts{table: unix.RT_TABLE_MAIN},
			testNetlinkAttrUint32(unix.RTA_OIF, index), testNetlinkAttrUint32(unix.RTA_PRIORITY, cost)))
	}
	return pair
}

func testLinuxIPv6Half(index uint32, dst, via string, source netip.Prefix, metric uint32) syscall.NetlinkMessage {
	attrs := [][]byte{
		testNetlinkAttrUint32(unix.RTA_OIF, index),
		testNetlinkAttrUint32(unix.RTA_PRIORITY, metric),
		testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(via).AsSlice()),
	}
	if source.IsValid() {
		attrs = append(attrs, testNetlinkAttrBytes(unix.RTA_SRC, source.Addr().AsSlice()))
	}
	msg := testNetlinkSplitRouteMessage(unix.AF_INET6, dst, testRouteOpts{table: unix.RT_TABLE_MAIN}, attrs...)
	if source.IsValid() {
		msg.Data[2] = byte(source.Bits())
	}
	return msg
}

// LinuxGatewayCoverage exercises the netlink path before testing the
// downstream gateway selectors. Only the first IPv6 source matches B and C.
func LinuxGatewayCoverage(t *testing.T, gateway string, upperIndex uint32, extra ...Address) State {
	t.Helper()
	addrs := []Address{address("2001:db8:1::10", 2), address("fe80::10%2", 2)}
	subnet := netip.MustParsePrefix("2001:db8:1::/64")
	rows := []syscall.NetlinkMessage{
		testLinuxIPv6Half(2, "::", gateway, netip.Prefix{}, 10),
		testLinuxIPv6Half(2, "8000::", gateway, netip.Prefix{}, 10),
		testLinuxIPv6Half(2, "::", "fe80::b", subnet, 100),
		testLinuxIPv6Half(upperIndex, "8000::", "fe80::c", subnet, 100),
	}
	state, err := linuxNetworkState(t.Context(), rows, map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}},
		append(addrs, extra...), nil)
	if err != nil {
		t.Fatal(err)
	}
	return state
}

func TestLinuxSplitCoverageKeepsIndependentPolicy(t *testing.T) {
	lan := address("192.168.1.10", 2)
	oif := testNetlinkAttrUint32(unix.RTA_OIF, 2)
	gw := func(ip string) []byte {
		return testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	policy := testNetlinkRouteMessageWithOpts(unix.AF_INET, testRouteOpts{table: 100}, oif, gw("192.168.1.1"))
	rows := []syscall.NetlinkMessage{
		testNetlinkRouteMessage(unix.AF_INET, oif, gw("192.168.1.1")),
		policy,
		testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif, gw("192.168.1.2")),
		testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif, gw("192.168.1.3")),
	}
	lookup := func(_, _ netip.Addr, protocol byte) (linuxDefaultRoute, error) {
		if protocol == unix.IPPROTO_UDP {
			return parseLinuxDefault(policy)
		}
		return linuxDefaultRoute{}, nil
	}
	for _, tc := range []struct {
		halves int
		want   []RouteOrigin
	}{
		{1, []RouteOrigin{RouteMain, RoutePolicyUDP}},
		{2, []RouteOrigin{RoutePolicyUDP}},
	} {
		state, err := linuxNetworkState(t.Context(), rows[:2+tc.halves], map[int]net.Interface{2: {Index: 2}}, []Address{lan}, lookup)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := (&Observer{}).Observe(state, time.Now())
		var got []RouteOrigin
		for _, route := range snap.Routes() {
			got = append(got, route.Origin)
		}
		if !slices.Equal(got, tc.want) {
			t.Fatalf("%d halves: origins %v, want %v", tc.halves, got, tc.want)
		}
	}
}

func TestLinuxCoveragePreservesSiblingSourcePrecedence(t *testing.T) {
	local, other := address("2001:db8:1::10", 2), address("2001:db8:2::10", 2)
	oif := testNetlinkAttrUint32(unix.RTA_OIF, 2)
	gw := func(ip string) []byte {
		return testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	specific := testNetlinkRouteMessage(unix.AF_INET6, oif, gw("fe80::d"), testNetlinkAttrBytes(unix.RTA_SRC, other.IP.AsSlice()))
	specific.Data[2] = 64
	subnet := netip.PrefixFrom(local.IP, 64).Masked()
	rows := []syscall.NetlinkMessage{
		testNetlinkRouteMessage(unix.AF_INET6, oif, gw("fe80::a")), specific,
		testLinuxIPv6Half(2, "::", "fe80::b", subnet, 10),
		testLinuxIPv6Half(2, "8000::", "fe80::c", netip.Prefix{}, 10),
	}
	state, err := linuxNetworkState(t.Context(), rows, map[int]net.Interface{2: {Index: 2}}, []Address{local, other}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := (&Observer{}).Observe(state, time.Now())
	got := snap.Routes()
	if len(got) != 1 || got[0].Source.Addr() != other.IP || got[0].Gateway != netip.MustParseAddr("fe80::d%2") {
		t.Fatalf("unrelated split changed the other source's preferred router: %+v", got)
	}
}

func TestLinuxPartialOverrideKeepsEqualAndBackupGateways(t *testing.T) {
	local := address("2001:db8:1::10", 2)
	subnet := netip.PrefixFrom(local.IP, 64).Masked()
	rows := []syscall.NetlinkMessage{testLinuxIPv6Half(2, "::", "fe80::d", subnet, 50)}
	for via, metric := range map[string]uint32{"fe80::a": 10, "fe80::b": 10, "fe80::c": 100} {
		for _, dst := range []string{"::", "8000::"} {
			rows = append(rows, testLinuxIPv6Half(2, dst, via, netip.Prefix{}, metric))
		}
	}
	state, err := linuxNetworkState(t.Context(), rows, map[int]net.Interface{2: {Index: 2}}, []Address{local}, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := (&Observer{}).Observe(state, time.Now())
	var gateways, exits []netip.Addr
	for _, r := range snap.Routes() {
		gateways = append(gateways, r.Gateway)
	}
	for _, e := range snap.State().forwarding() {
		exits = append(exits, e.hop.gateway)
	}
	ip := netip.MustParseAddr
	if !slices.Equal(gateways, []netip.Addr{ip("fe80::a%2"), ip("fe80::b%2"), ip("fe80::c%2")}) ||
		!slices.Equal(exits, []netip.Addr{ip("fe80::d%2"), ip("fe80::a%2"), ip("fe80::b%2")}) {
		t.Fatalf("expected a lower override, tied upper exits and a backup: exits=%v gateways=%v", exits, gateways)
	}
}

type LinuxRouteTransition struct {
	Name          string
	Before, After State
}

// LinuxStableTransitions feeds the real netlink decoder into the live ICE tests.
func LinuxStableTransitions(t *testing.T) []LinuxRouteTransition {
	t.Helper()
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}, 4: {Index: 4}}
	v4 := []Address{address("192.168.1.10", 2), address("10.8.0.2", 3), address("10.9.0.2", 4)}
	v6 := address("2001:db8:1::10", 2)
	dual := []Address{v4[0], v4[1], v6}
	oif := func(i uint32) []byte { return testNetlinkAttrUint32(unix.RTA_OIF, i) }
	metric := func(m uint32) []byte { return testNetlinkAttrUint32(unix.RTA_PRIORITY, m) }
	half := func(index uint32, dst, source string) syscall.NetlinkMessage {
		attrs := [][]byte{oif(index)}
		if source != "" {
			attrs = append(attrs, testNetlinkAttrBytes(unix.RTA_SRC, netip.MustParseAddr(source).AsSlice()))
		}
		msg := testNetlinkSplitRouteMessage(unix.AF_INET6, dst, testRouteOpts{table: unix.RT_TABLE_MAIN}, attrs...)
		if source != "" {
			msg.Data[2] = 64
		}
		return msg
	}
	lan := testNetlinkRouteMessage(unix.AF_INET, oif(2), metric(10))
	state := func(addrs []Address, rows ...syscall.NetlinkMessage) State {
		t.Helper()
		s, err := linuxNetworkState(t.Context(), append([]syscall.NetlinkMessage{lan}, rows...), active, addrs, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	ranked := func(cost uint32, extra ...syscall.NetlinkMessage) State {
		rows := []syscall.NetlinkMessage{
			testNetlinkRouteMessage(unix.AF_INET, oif(3), metric(cost)),
			testNetlinkRouteMessage(unix.AF_INET, oif(4), metric(30)),
		}
		return state(v4, append(rows, extra...)...)
	}
	full := testNetlinkRouteMessage(unix.AF_INET6, oif(2))
	lower := half(2, "::", "2001:db8:1::")
	unused := half(3, "::", "")
	plain, redundant, reordered := ranked(20), ranked(20, testLinuxIPv4Pair(2, 10)[0]), ranked(40)
	return []LinuxRouteTransition{
		{"fully covered gateway replaced", LinuxGatewayCoverage(t, "fe80::a", 2), LinuxGatewayCoverage(t, "fe80::d", 2)},
		{"IPv4 only", plain, ranked(20, unused)},
		{"unmatched source", state(dual, full), state(dual, full, half(2, "::", "2001:db8:9::"), half(2, "8000::", "2001:db8:9::"))},
		{"same hop for matched source", state(dual, full), state(dual, full, lower, half(2, "8000::", "2001:db8:1::"))},
		{"masked for every local source", state(dual, full, lower), state(dual, full, lower, unused)},
		{"redundant half", plain, redundant},
		{"backup reorder with half", redundant, reordered},
		{"backup reorder without half", plain, reordered},
	}
}

func TestLinuxCompetingPairsRankIndependentlyOfUnderlyingDefaults(t *testing.T) {
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}}
	addrs := []Address{address("10.8.0.2", 2), address("10.9.0.2", 3)}
	var observer Observer
	observe := func(defaultB uint32, pairs ...[]syscall.NetlinkMessage) Snapshot {
		t.Helper()
		messages := []syscall.NetlinkMessage{
			testNetlinkRouteMessage(unix.AF_INET, testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrUint32(unix.RTA_PRIORITY, 50)),
			testNetlinkRouteMessage(unix.AF_INET, testNetlinkAttrUint32(unix.RTA_OIF, 3), testNetlinkAttrUint32(unix.RTA_PRIORITY, defaultB)),
		}
		for _, pair := range pairs {
			messages = append(messages, pair...)
		}
		state, err := linuxNetworkState(t.Context(), messages, active, addrs, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	plain := observe(100)
	split := observe(100, testLinuxIPv4Pair(2, 200))
	if split.GenerationID() == plain.GenerationID() || split.EgressGenerationID() != plain.EgressGenerationID() ||
		!split.State().SameNetwork(plain.State()) || len(split.Routes()) != 2 || split.Routes()[1].Metric != 200 {
		t.Fatalf("same exit needs a fresh rank without replacing the network: %+v -> %+v", plain.Routes(), split.Routes())
	}
	crossed := observe(30, testLinuxIPv4Pair(2, 200))
	if !split.State().SameNetwork(crossed.State()) || crossed.EgressGenerationID() != plain.EgressGenerationID() {
		t.Fatal("a masked /0 took over from a /1")
	}
	for _, cost := range []uint32{20, 60} {
		both := observe(100, testLinuxIPv4Pair(2, 10), testLinuxIPv4Pair(3, cost))
		got := both.Routes()
		if len(got) != 2 || got[0].InterfaceIndex != 2 || got[0].Metric != 10 || got[1].Metric != cost ||
			both.EgressGenerationID() != plain.EgressGenerationID() {
			t.Fatalf("ICE must use both pair costs while A keeps both halves: %+v", both)
		}
	}
	if back := observe(100); !plain.State().Equivalent(back.State()) || back.EgressGenerationID() != plain.EgressGenerationID() {
		t.Fatal("removing redundant splits should restore ordinary ranking without retiring the network")
	}
	// The cheaper /0 on link 2 must not outrank link 3's better /1s.
	moved := observe(100, testLinuxIPv4Pair(2, 200), testLinuxIPv4Pair(3, 100))
	if got := moved.Routes(); moved.EgressGenerationID() == plain.EgressGenerationID() ||
		len(got) != 2 || got[0].InterfaceIndex != 3 || got[0].Metric != 100 || got[1].Metric != 200 {
		t.Fatalf("wrong competing pair order or missed exit change: %+v", got)
	}
}

func TestLinuxOneHalfLeavesOtherDestinationsAndFamiliesIndependent(t *testing.T) {
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}}
	addrs := []Address{address("192.168.1.2", 2), address("2001:db8::2", 2)}
	var observer Observer
	observe := func(v4Cost, v6Cost uint32, halves ...syscall.NetlinkMessage) Snapshot {
		t.Helper()
		ordinary := func(family byte, index, cost uint32) syscall.NetlinkMessage {
			return testNetlinkRouteMessage(family, testNetlinkAttrUint32(unix.RTA_OIF, index), testNetlinkAttrUint32(unix.RTA_PRIORITY, cost))
		}
		defaults := []syscall.NetlinkMessage{
			ordinary(unix.AF_INET, 2, 50), ordinary(unix.AF_INET, 3, v4Cost),
			ordinary(unix.AF_INET6, 2, 50), ordinary(unix.AF_INET6, 3, v6Cost),
		}
		state, err := linuxNetworkState(t.Context(), append(defaults, halves...), active, addrs, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	base := observe(100, 100)
	lower := testLinuxIPv4Pair(2, 200)[0]
	if redundant := observe(100, 100, lower); redundant.GenerationID() != base.GenerationID() {
		t.Fatal("redundant half changed the observation without adding a candidate")
	}
	upperMoved := observe(10, 100, lower)
	if upperMoved.EgressGenerationID() == base.EgressGenerationID() {
		t.Fatal("IPv4 upper half did not follow the default")
	}
	v6Moved := observe(10, 10, lower)
	if v6Moved.EgressGenerationID() == upperMoved.EgressGenerationID() {
		t.Fatal("IPv4 split suppressed an IPv6 default change")
	}
	if removed := observe(10, 10); removed.EgressGenerationID() == v6Moved.EgressGenerationID() {
		t.Fatal("removing the only lower half did not move traffic back to the default")
	}
}

func TestLinuxSourceSpecificHalfOverridesBroaderSplit(t *testing.T) {
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}}
	a, b := address("2001:db8:1::2", 2), address("2001:db8:2::2", 3)
	route := func(index uint32, dst string, bits byte, metric uint32) syscall.NetlinkMessage {
		attrs := [][]byte{testNetlinkAttrUint32(unix.RTA_OIF, index), testNetlinkAttrUint32(unix.RTA_PRIORITY, metric)}
		if bits > 0 {
			attrs = append(attrs, testNetlinkAttrBytes(unix.RTA_SRC, a.IP.AsSlice()))
		}
		msg := testNetlinkRouteMessage(unix.AF_INET6, attrs...)
		if dst != "" {
			msg = testNetlinkSplitRouteMessage(unix.AF_INET6, dst, testRouteOpts{table: unix.RT_TABLE_MAIN}, attrs...)
		}
		msg.Data[2] = bits
		return msg
	}
	for _, broad := range []byte{0, 48} {
		var observer Observer
		observe := func(extra ...syscall.NetlinkMessage) Snapshot {
			t.Helper()
			messages := []syscall.NetlinkMessage{
				route(2, "", 64, 50), route(3, "::", broad, 20), route(3, "8000::", broad, 20),
			}
			state, err := linuxNetworkState(t.Context(), append(messages, extra...), active, []Address{a, b}, nil)
			if err != nil {
				t.Fatal(err)
			}
			snap, _ := observer.Observe(state, time.Now())
			return snap
		}
		base := observe()
		lower := route(2, "::", 64, 100)
		one := observe(lower)
		if one.EgressGenerationID() == base.EgressGenerationID() || !slices.Equal(base.Routes(), one.Routes()) {
			t.Fatalf("source /64 must reclaim the lower half from /%d without creating a default: %+v -> %+v", broad, base, one)
		}
		shadowed := observe(lower, route(3, "::", 56, 1))
		if !shadowed.State().Equivalent(one.State()) {
			t.Fatal("a cheaper but less specific half won for the only matching local source")
		}
		both := observe(lower, route(2, "8000::", 64, 100))
		if both.EgressGenerationID() == one.EgressGenerationID() || both.State().SameNetwork(base.State()) {
			t.Fatal("second scoped half failed to reclaim the upper exit")
		}
		if back := observe(); !back.State().Equivalent(base.State()) || back.EgressGenerationID() == both.EgressGenerationID() {
			t.Fatal("removing the source override did not restore the broader exit")
		}
	}
}

func TestLinuxScopedHalfDoesNotBindAnUnusedStandby(t *testing.T) {
	var observer Observer
	observe := func(ip string) Snapshot {
		t.Helper()
		standby := address(ip, 3)
		half := testNetlinkSplitRouteMessage(unix.AF_INET6, "::", testRouteOpts{table: unix.RT_TABLE_MAIN},
			testNetlinkAttrUint32(unix.RTA_OIF, 3), testNetlinkAttrBytes(unix.RTA_SRC, standby.IP.AsSlice()))
		half.Data[2] = 64
		state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{half},
			map[int]net.Interface{3: {Index: 3}}, []Address{standby}, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	a, b := observe("2001:db8::1"), observe("2001:db8::2")
	if a.GenerationID() == b.GenerationID() || a.EgressGenerationID() != b.EgressGenerationID() || len(b.Routes()) != 0 {
		t.Fatal("a scoped half should follow the local address without creating an egress dependency")
	}
}

func TestLinuxSplitDestinationPrecedesSourceSpecificDefault(t *testing.T) {
	a, b := address("2001:db8:2::2", 3), address("2001:db8:3::2", 3)
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	oif := testNetlinkAttrUint32(unix.RTA_OIF, 3)
	gw := func(ip string) []byte {
		return testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	old := testNetlinkRouteMessage(unix.AF_INET6, oif, gw("fe80::5"), testNetlinkAttrBytes(unix.RTA_SRC, a.IP.AsSlice()))
	old.Data[2] = 128
	full := testNetlinkRouteMessage(unix.AF_INET6, oif, gw("fe80::4"))
	for _, scoped := range []bool{false, true} {
		half := func(dst string) syscall.NetlinkMessage {
			msg := testNetlinkSplitRouteMessage(unix.AF_INET6, dst, main, oif, gw("fe80::6"), testNetlinkAttrBytes(unix.RTA_SRC, a.IP.AsSlice()))
			if scoped {
				msg.Data[2] = 64
			}
			return msg
		}
		var observer Observer
		observe := func(messages ...syscall.NetlinkMessage) Snapshot {
			t.Helper()
			state, err := linuxNetworkState(t.Context(), messages, map[int]net.Interface{3: {Index: 3}}, []Address{a, b}, nil)
			if err != nil {
				t.Fatal(err)
			}
			snap, _ := observer.Observe(state, time.Now())
			return snap
		}
		before := observe(old, full)
		after := observe(old, full, half("::"), half("8000::"))
		if before.EgressGenerationID() == after.EgressGenerationID() {
			t.Fatal("split gateway change went unnoticed")
		}
		for _, addr := range []Address{a, b} {
			want := netip.MustParseAddr("fe80::6%3")
			if scoped && addr.IP == b.IP {
				want = netip.MustParseAddr("fe80::4%3")
			}
			var got []netip.Addr
			for _, route := range after.Routes() {
				if route.AppliesTo(3, addr.IP) {
					got = append(got, route.Gateway)
				}
			}
			if !slices.Equal(got, []netip.Addr{want}) {
				t.Fatalf("scoped=%t source=%v gateways=%v want=%v", scoped, addr.IP, got, want)
			}
		}
	}
}

func TestLinuxCrossFamilyNextHops(t *testing.T) {
	oif := testNetlinkAttrUint32(unix.RTA_OIF, 3)
	via := func(ip string) []byte {
		value := binary.NativeEndian.AppendUint16(nil, unix.AF_INET6)
		return testNetlinkAttrBytes(unix.RTA_VIA, append(value, netip.MustParseAddr(ip).AsSlice()...))
	}
	half := func(dst, gateway string) syscall.NetlinkMessage {
		return testNetlinkSplitRouteMessage(unix.AF_INET, dst, testRouteOpts{table: unix.RT_TABLE_MAIN}, oif, via(gateway))
	}
	var observer Observer
	observe := func(messages ...syscall.NetlinkMessage) Snapshot {
		t.Helper()
		state, err := linuxNetworkState(t.Context(), messages, map[int]net.Interface{3: {Index: 3}}, []Address{address("10.8.0.2", 3)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	one := testNetlinkRouteMessage(unix.AF_INET, oif, via("fe80::1"))
	two := testNetlinkRouteMessage(unix.AF_INET, oif, via("fe80::2"))
	a, b := observe(one), observe(two)
	if len(a.Routes()) != 1 || a.Routes()[0].Gateway != netip.MustParseAddr("fe80::1%3") ||
		!a.Routes()[0].AppliesTo(3, netip.MustParseAddr("10.8.0.2")) || a.EgressGenerationID() == b.EgressGenerationID() {
		t.Fatalf("lost cross-family default: %+v -> %+v", a, b)
	}
	lower := half("0.0.0.0", "fe80::1")
	if got := observe(lower, half("128.0.0.0", "fe80::2")).Routes(); len(got) != 0 {
		t.Fatalf("different next hops paired: %+v", got)
	}
	if got := observe(lower, half("128.0.0.0", "fe80::1")).Routes(); len(got) != 1 || got[0].Gateway != a.Routes()[0].Gateway || got[0].Family != 4 {
		t.Fatalf("missing split default: %+v", got)
	}
	both := observe(one, lower, half("128.0.0.0", "fe80::1"), half("0.0.0.0", "fe80::2"), half("128.0.0.0", "fe80::2"))
	if len(both.Routes()) != 2 || both.Routes()[0].Gateway != a.Routes()[0].Gateway || both.Routes()[1].Gateway != b.Routes()[0].Gateway {
		t.Fatalf("competing pairs hid a next hop: %+v", both.Routes())
	}
	for _, bad := range [][]byte{nil, {unix.AF_INET6}, {0, 0, 1, 2, 3, 4}, binary.NativeEndian.AppendUint16(nil, unix.AF_INET6),
		append(binary.NativeEndian.AppendUint16(nil, unix.AF_INET6), 1, 2, 3, 4)} {
		msg := testNetlinkRouteMessage(unix.AF_INET, oif, testNetlinkAttrBytes(unix.RTA_VIA, bad))
		if entry, err := parseLinuxDefault(msg); err != nil || entry.InterfaceIndex != 0 {
			t.Fatalf("malformed rtvia %v: %+v err=%v", bad, entry, err)
		}
	}
}
