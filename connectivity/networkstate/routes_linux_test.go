//go:build linux

package networkstate

import (
	"encoding/binary"
	"errors"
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
		calls := make(map[netip.Addr]int)
		state, err := linuxNetworkState(t.Context(), messages, active, addresses, func(ip, _ netip.Addr, protocol byte) (linuxDefaultRoute, error) {
			calls[ip]++
			if ip != source.IP && ip != other.IP {
				t.Fatalf("unrelated lookup for %v", ip)
			}
			if ip == source.IP && protocol == unix.IPPROTO_UDP {
				return selected, nil
			}
			return linuxDefaultRoute{}, nil
		})
		wantCalls := 2
		if selected.table == 51820 {
			wantCalls = len(linuxLookupIPv6) + 1
		}
		if err != nil || calls[source.IP] != wantCalls || calls[other.IP] != 2 {
			t.Fatalf("routes=%v err=%v lookups=%v", state.Routes, err, calls)
		}
		snap, _ := observer.Observe(state, time.Unix(1000, 0))
		return snap
	}

	only := observe(policy)
	if !slices.Equal(only.LocalAddresses(), []netip.Addr{primary.IP, source.IP, other.IP, netip.MustParseAddr("fe80::5%3")}) {
		t.Fatalf("policy-only addresses: %v", only.LocalAddresses())
	}
	mixed := observe(policy, main)
	if !slices.Equal(mixed.LocalAddresses(), []netip.Addr{primary.IP, source.IP, other.IP, netip.MustParseAddr("fe80::5%3")}) {
		t.Fatalf("mixed addresses: %v", mixed.LocalAddresses())
	}
	wantPolicy := selected.Route
	wantPolicy.Source = netip.PrefixFrom(source.IP, source.IP.BitLen())
	wantPolicy.Origin = RoutePolicyUDP
	if got := mixed.Routes(); len(got) != 2 || got[0].InterfaceIndex != 2 || got[1] != wantPolicy {
		t.Fatalf("mixed defaults: %v", got)
	}
	selected.table = 100
	unmatched := observe(main, policy)
	if len(unmatched.Routes()) != 1 || !slices.Contains(unmatched.LocalAddresses(), source.IP) || unmatched.GenerationID() != mixed.GenerationID()+1 {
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
		state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{msg}, active, []Address{local}, func(_, _ netip.Addr, protocol byte) (linuxDefaultRoute, error) {
			if protocol == unix.IPPROTO_TCP {
				return linuxDefaultRoute{}, nil
			}
			return selected, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		snap, changed := observer.Observe(state, time.Unix(int64(i), 0))
		if !changed || snap.GenerationID() != uint64(i+1) || len(snap.Routes()) != 1 || snap.Routes()[0].Gateway != router {
			t.Fatalf("gateway switch missed: %+v", snap)
		}
	}
}

func TestLinuxLookupMatchesSourceAndProtocol(t *testing.T) {
	for _, tc := range []struct {
		ip, target       string
		family, protocol uint8
		flags            uint32
	}{
		{"192.0.2.2", "198.51.100.1", unix.AF_INET, unix.IPPROTO_TCP, unix.RTM_F_FIB_MATCH | unix.RTM_F_LOOKUP_TABLE},
		{"2001:db8:1::2", "2001:db8:2::1", unix.AF_INET6, unix.IPPROTO_UDP, unix.RTM_F_FIB_MATCH},
	} {
		source, target := netip.MustParseAddr(tc.ip), netip.MustParseAddr(tc.target)
		messages, err := syscall.ParseNetlinkMessage(linuxRouteRequest(source, target, tc.protocol))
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
		want := map[uint16][]byte{unix.RTA_SRC: source.AsSlice(), unix.RTA_DST: target.AsSlice(), unix.RTA_IP_PROTO: {tc.protocol}}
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

func TestLinuxPolicyRequiresMatchingEvidence(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{{Index: 2, Flags: net.FlagUp}})
	local := address("2001:db8:1::5", 2)
	candidate := testNetlinkRouteMessageWithOpts(unix.AF_INET6, testRouteOpts{table: 100},
		testNetlinkAttrUint32(unix.RTA_OIF, 2))
	selected := linuxDefaultRoute{table: 100, Route: Route{Family: 6, InterfaceIndex: 2}}
	other := linuxDefaultRoute{table: unix.RT_TABLE_MAIN, Route: Route{Family: 6, InterfaceIndex: 3}}
	for _, tc := range []struct {
		name          string
		first, second linuxDefaultRoute
		err           error
		wantRouter    bool
	}{
		{"only second matches", other, selected, nil, false},
		{"only first matches", selected, other, nil, false},
		{"consistent match", selected, selected, nil, true},
		{"both targets use other defaults", other, other, nil, false},
		{"no applicable rule", linuxDefaultRoute{}, linuxDefaultRoute{}, nil, false},
		{"two more specific destinations", linuxDefaultRoute{}, linuxDefaultRoute{}, errLinuxNotDefault, false},
		{"lookup unavailable", linuxDefaultRoute{}, linuxDefaultRoute{}, unix.EOPNOTSUPP, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(source, target netip.Addr, _ byte) (linuxDefaultRoute, error) {
				if target == linuxLookupIPv6[0] {
					return tc.first, tc.err
				}
				return tc.second, tc.err
			}
			state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{candidate}, active, []Address{local}, lookup)
			if err != nil {
				t.Fatal(err)
			}
			snapshot, _ := (&Observer{}).Observe(state, time.Now())
			if !slices.Contains(snapshot.LocalAddresses(), local.IP) || (len(snapshot.Routes()) > 0) != tc.wantRouter {
				t.Fatalf("addresses=%v routes=%v", snapshot.LocalAddresses(), snapshot.Routes())
			}
		})
	}
}

func TestLinuxIPv6SourcePrefixIsNotAnInterfaceDefault(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{{Index: 2, Flags: net.FlagUp}})
	a, b := address("2001:db8:1::5", 2), address("2001:db8:2::5", 2)
	oif := testNetlinkAttrUint32(unix.RTA_OIF, 2)
	msg := testNetlinkRouteMessage(unix.AF_INET6, oif, testNetlinkAttrBytes(unix.RTA_SRC, a.IP.AsSlice()))
	msg.Data[2] = 64 // rtm_src_len
	state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{msg}, active, []Address{a, b}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Routes) != 1 || state.Routes[0].Source != netip.MustParsePrefix("2001:db8:1::/64") {
		t.Fatalf("source prefix lost: %+v", state.Routes)
	}
	snapshot, _ := (&Observer{}).Observe(state, time.Now())
	if !slices.Equal(snapshot.LocalAddresses(), []netip.Addr{a.IP, b.IP}) || snapshot.Routes()[0].AppliesTo(2, b.IP) || snapshot.Routes()[0].Origin != RouteMain {
		t.Fatalf("scoped main default: %+v", snapshot)
	}
	for _, bad := range []syscall.NetlinkMessage{
		testNetlinkRouteMessage(unix.AF_INET6, oif),
		testNetlinkRouteMessage(unix.AF_INET6, oif, testNetlinkAttrBytes(unix.RTA_SRC, []byte{10, 0, 0, 1})),
	} {
		bad.Data[2] = 64
		if entry, err := parseLinuxDefault(bad); err != nil || entry.InterfaceIndex != 0 {
			t.Fatalf("invalid source broadened: %+v %v", entry, err)
		}
	}
}

func TestLinuxFIBErrorsDistinguishNoRuleFromUncertainResult(t *testing.T) {
	for _, tc := range []struct {
		errno syscall.Errno
		want  error
	}{
		{unix.ENETUNREACH, nil},
		{unix.EHOSTUNREACH, unix.EHOSTUNREACH},
		{unix.EOPNOTSUPP, unix.EOPNOTSUPP},
	} {
		data := make([]byte, unix.NLMSG_HDRLEN+4)
		header := unix.NlMsghdr{Len: uint32(len(data)), Type: unix.NLMSG_ERROR}
		if _, err := binary.Encode(data, binary.NativeEndian, header); err != nil {
			t.Fatal(err)
		}
		binary.NativeEndian.PutUint32(data[unix.NLMSG_HDRLEN:], uint32(-int32(tc.errno)))
		if got, err := linuxFIBReply(data); !errors.Is(err, tc.want) || got.InterfaceIndex != 0 {
			t.Fatalf("%v returned route %+v, error %v", tc.errno, got, err)
		}
	}
	if _, err := linuxFIBReply(nil); !errors.Is(err, errLinuxRouteReply) {
		t.Fatalf("empty netlink reply: %v", err)
	}
}

func TestLinuxPolicySamplesDoNotReplaceMainOrCrossProtocols(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{{Index: 2, Flags: net.FlagUp}})
	local := address("192.168.1.2", 2)
	route := func(table byte, gateway string) syscall.NetlinkMessage {
		return testNetlinkRouteMessageWithOpts(unix.AF_INET, testRouteOpts{table: table}, testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(gateway).AsSlice()))
	}
	dump := []syscall.NetlinkMessage{route(unix.RT_TABLE_MAIN, "192.168.1.1"), route(100, "192.168.1.3"), route(101, "192.168.1.4")}
	main, _ := parseLinuxDefault(dump[0])
	udp, _ := parseLinuxDefault(dump[1])
	tcp, _ := parseLinuxDefault(dump[2])
	for _, tc := range []struct {
		name           string
		secondUDP, tcp linuxDefaultRoute
		want           map[RouteOrigin]netip.Addr
	}{
		{"one rule for a sample only", main, main, map[RouteOrigin]netip.Addr{RouteMain: main.Gateway}},
		{"split transports", udp, tcp, map[RouteOrigin]netip.Addr{RouteMain: main.Gateway, RoutePolicyUDP: udp.Gateway, RoutePolicyTCP: tcp.Gateway}},
		{"TCP still uses main", udp, main, map[RouteOrigin]netip.Addr{RouteMain: main.Gateway, RoutePolicyUDP: udp.Gateway}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, err := linuxNetworkState(t.Context(), dump, active, []Address{local}, func(source, target netip.Addr, protocol byte) (linuxDefaultRoute, error) {
				if protocol == unix.IPPROTO_TCP {
					return tc.tcp, nil
				}
				if target == linuxLookupIPv4[0] {
					return udp, nil
				}
				return tc.secondUDP, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			snap, _ := (&Observer{}).Observe(state, time.Now())
			got := snap.Routes()
			if len(got) != len(tc.want) {
				t.Fatal(got)
			}
			for _, r := range got {
				if !r.AppliesTo(2, local.IP) || r.Gateway != tc.want[r.Origin] {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestUnreachableSamplesLeaveIPv6PeerOpportunity(t *testing.T) {
	local := address("2001:db8:1::7", 2)
	peer := netip.MustParseAddr("2001:db8:2::7")
	msg := testNetlinkRouteMessageWithOpts(unix.AF_INET6, testRouteOpts{table: 100},
		testNetlinkAttrUint32(unix.RTA_OIF, 2), testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr("fe80::2").AsSlice()))
	lookup := func(_, target netip.Addr, _ byte) (linuxDefaultRoute, error) {
		if target == peer {
			return parseLinuxDefault(msg)
		}
		// linuxFIBReply represents ENETUNREACH for a sampled address this way.
		return linuxDefaultRoute{}, nil
	}
	state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{msg}, map[int]net.Interface{2: {Index: 2}}, []Address{local}, lookup)
	if err != nil {
		t.Fatal(err)
	}
	snap, _ := (&Observer{}).Observe(state, time.Now())
	actual, err := lookup(local.IP, peer, unix.IPPROTO_UDP)
	if err != nil || !actual.AppliesTo(2, local.IP) || len(snap.Routes()) != 0 || !slices.Equal(snap.LocalAddresses(), []netip.Addr{local.IP}) {
		t.Fatalf("snapshot=%+v peer route=%+v err=%v", snap, actual, err)
	}
}
