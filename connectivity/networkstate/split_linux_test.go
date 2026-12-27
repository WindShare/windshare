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
			"redundant pair on the preferred exit",
			[]syscall.NetlinkMessage{physical, route(3, "", 50)},
			[]syscall.NetlinkMessage{physical, route(3, "", 50), lower, upper}, false,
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

func TestLinuxCompetingPairsRankIndependentlyOfUnderlyingDefaults(t *testing.T) {
	// The cheaper /0 on link 2 must not outrank link 3's better /1s.
	var messages []syscall.NetlinkMessage
	for _, link := range []struct{ index, ordinary, pair uint32 }{{2, 10, 200}, {3, 50, 100}} {
		oif := testNetlinkAttrUint32(unix.RTA_OIF, link.index)
		messages = append(messages, testNetlinkRouteMessage(unix.AF_INET, oif, testNetlinkAttrUint32(unix.RTA_PRIORITY, link.ordinary)))
		for _, dst := range []string{"0.0.0.0", "128.0.0.0"} {
			messages = append(messages, testNetlinkSplitRouteMessage(unix.AF_INET, dst, testRouteOpts{table: unix.RT_TABLE_MAIN},
				oif, testNetlinkAttrUint32(unix.RTA_PRIORITY, link.pair)))
		}
	}
	state, err := linuxNetworkState(t.Context(), messages, map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := (&Observer{}).Observe(state, time.Now())
	if got := snap.Routes(); len(got) != 2 || got[0].InterfaceIndex != 3 || got[0].Metric != 100 || got[1].Metric != 200 {
		t.Fatalf("wrong competing pair order: %+v", got)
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
