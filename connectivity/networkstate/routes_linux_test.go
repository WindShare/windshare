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

func TestLinuxPolicyRoutesFollowBoundSources(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{{Index: 2, Flags: net.FlagUp}, {Index: 3, Flags: net.FlagUp}})
	source := address("2001:db8:1::10", 3)
	other := address("2001:db8:2::10", 3)
	primary := address("2001:db8:3::10", 2)
	policy := testNetlinkRouteMessageWithOpts(unix.AF_INET6, testRouteOpts{table: unix.RT_TABLE_COMPAT},
		testNetlinkAttrUint32(unix.RTA_TABLE, 51820),
		testNetlinkAttrUint32(unix.RTA_OIF, 3),
		testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr("fe80::1").AsSlice()))
	main := testNetlinkRouteMessage(unix.AF_INET6, testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrUint32(unix.RTA_PRIORITY, 100))
	selected := linuxDefaultRoute{table: 51820, Route: Route{InterfaceIndex: 3, Family: 6, Gateway: netip.MustParseAddr("fe80::1%3")}}
	observer := Observer{}
	observe := func(messages ...syscall.NetlinkMessage) Snapshot {
		t.Helper()
		addresses := []Address{source, other, primary, address("fe80::5%3", 3)}
		calls := 0
		routes, err := linuxRoutes(messages, active, addresses, func(ip netip.Addr) (linuxDefaultRoute, bool) {
			calls++
			if ip != source.IP && ip != other.IP {
				t.Fatalf("unrelated lookup for %v", ip)
			}
			return selected, ip == source.IP
		})
		if err != nil || calls != 2 {
			t.Fatalf("routes=%v err=%v lookups=%d", routes, err, calls)
		}
		snap, _ := observer.Observe(State{Addresses: addresses, Routes: routes}, time.Unix(1000, 0))
		return snap
	}

	only := observe(policy)
	if !slices.Equal(only.LocalAddresses(), []netip.Addr{source.IP, netip.MustParseAddr("fe80::5%3")}) {
		t.Fatalf("policy-only addresses: %v", only.LocalAddresses())
	}
	mixed := observe(policy, main)
	if !slices.Equal(mixed.LocalAddresses(), []netip.Addr{primary.IP, source.IP, netip.MustParseAddr("fe80::5%3")}) {
		t.Fatalf("mixed addresses: %v", mixed.LocalAddresses())
	}
	wantPolicy := selected.Route
	wantPolicy.Source = source.IP
	if got := mixed.Routes(); len(got) != 2 || got[0].InterfaceIndex != 2 || got[1] != wantPolicy {
		t.Fatalf("mixed defaults: %v", got)
	}
	selected.table = 100
	unmatched := observe(main, policy)
	if len(unmatched.Routes()) != 1 || slices.Contains(unmatched.LocalAddresses(), source.IP) || unmatched.GenerationID() != mixed.GenerationID()+1 {
		t.Fatalf("changed rule left stale state: %+v", unmatched)
	}
}

func TestLinuxPolicyGatewayChangesAdvanceGeneration(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{{Index: 2, Flags: net.FlagUp}})
	local := address("192.0.2.2", 2)
	observer := Observer{}
	for i, gw := range []string{"192.0.2.1", "192.0.2.3"} {
		router := netip.MustParseAddr(gw)
		msg := testNetlinkRouteMessageWithOpts(unix.AF_INET, testRouteOpts{table: 100},
			testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrBytes(unix.RTA_GATEWAY, router.AsSlice()))
		selected := linuxDefaultRoute{table: 100, Route: Route{InterfaceIndex: 2, Gateway: router, Family: 4}}
		routes, err := linuxRoutes([]syscall.NetlinkMessage{msg}, active, []Address{local}, func(netip.Addr) (linuxDefaultRoute, bool) { return selected, true })
		if err != nil {
			t.Fatal(err)
		}
		snap, changed := observer.Observe(State{Addresses: []Address{local}, Routes: routes}, time.Unix(int64(i), 0))
		if !changed || snap.GenerationID() != uint64(i+1) || len(snap.Routes()) != 1 || snap.Routes()[0].Gateway != router {
			t.Fatalf("gateway switch missed: %+v", snap)
		}
	}
}

func TestLinuxLookupMatchesUnmarkedSourceBoundUDP(t *testing.T) {
	for _, tc := range []struct {
		ip, target string
		family     uint8
		flags      uint32
	}{
		{"192.0.2.2", "198.51.100.1", unix.AF_INET, unix.RTM_F_FIB_MATCH | unix.RTM_F_LOOKUP_TABLE},
		{"2001:db8:1::2", "2001:db8:2::1", unix.AF_INET6, unix.RTM_F_FIB_MATCH},
	} {
		source, target := netip.MustParseAddr(tc.ip), netip.MustParseAddr(tc.target)
		messages, err := syscall.ParseNetlinkMessage(linuxRouteRequest(source, target))
		if err != nil || len(messages) != 1 {
			t.Fatalf("messages=%v err=%v", messages, err)
		}
		msg := messages[0]
		if msg.Header.Type != unix.RTM_GETROUTE || msg.Header.Flags != unix.NLM_F_REQUEST {
			t.Fatal(msg.Header)
		}
		var hdr unix.RtMsg
		if _, err := binary.Decode(msg.Data, binary.NativeEndian, &hdr); err != nil || hdr.Family != tc.family || hdr.Flags != tc.flags || int(hdr.Src_len) != source.BitLen() || int(hdr.Dst_len) != target.BitLen() {
			t.Fatalf("header=%v err=%v", hdr, err)
		}
		// syscall only dispatches route attribute parsing for route replies.
		msg.Header.Type = unix.RTM_NEWROUTE
		attrs, err := syscall.ParseNetlinkRouteAttr(&msg)
		if err != nil {
			t.Fatal(err)
		}
		want := map[uint16][]byte{unix.RTA_SRC: source.AsSlice(), unix.RTA_DST: target.AsSlice(), unix.RTA_IP_PROTO: {unix.IPPROTO_UDP}}
		for _, attr := range attrs {
			if !slices.Equal(want[attr.Attr.Type], attr.Value) {
				t.Fatalf("unexpected route selector: %v", attr)
			}
			delete(want, attr.Attr.Type)
		}
		if len(want) > 0 {
			t.Fatalf("missing route selectors: %v", want)
		}
	}
}
