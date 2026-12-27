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
	active := map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}}
	addrs := []Address{address("192.168.1.2", 2), address("10.8.0.2", 3)}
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
	for _, tc := range []struct {
		name          string
		before, after []syscall.NetlinkMessage
		change        bool
	}{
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
				a.State().Equivalent(b.State()) == tc.change {
				t.Fatalf("want change=%t: before=%+v after=%+v", tc.change, a.Routes(), b.Routes())
			}
			if c := observe(tc.before); !a.State().Equivalent(c.State()) || (c.GenerationID() != b.GenerationID()) != tc.change {
				t.Fatalf("reverse transition did not restore the previous exit: %+v", c.Routes())
			}
		})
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

func TestLinuxSplitRejectsUnsupportedNextHops(t *testing.T) {
	via := binary.NativeEndian.AppendUint16(nil, unix.AF_INET6)
	for _, dst := range []string{"0.0.0.0", "128.0.0.0"} {
		msg := testNetlinkSplitRouteMessage(unix.AF_INET, dst, testRouteOpts{table: unix.RT_TABLE_MAIN},
			testNetlinkAttrUint32(unix.RTA_OIF, 3),
			testNetlinkAttrBytes(unix.RTA_VIA, append(via, netip.MustParseAddr("2001:db8::5").AsSlice()...)))
		if _, coverage, err := parseLinuxRoute(msg); err != nil || coverage != 0 {
			t.Fatalf("unsupported gateway parsed as on-link: coverage=%d err=%v", coverage, err)
		}
	}
}
