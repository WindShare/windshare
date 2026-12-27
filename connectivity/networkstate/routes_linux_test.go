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
	selected := linuxDefaultRoute{table: 51820, InterfaceIndex: 3, Family: 6, Gateway: netip.MustParseAddr("fe80::1%3")}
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
		selected := linuxDefaultRoute{table: 100, InterfaceIndex: 2, Gateway: router, Family: 4}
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
	selected := linuxDefaultRoute{table: 100, Family: 6, InterfaceIndex: 2}
	other := linuxDefaultRoute{table: unix.RT_TABLE_MAIN, Family: 6, InterfaceIndex: 3}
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

func TestLinuxSourcePairCanRedirectWithoutOwningTheSource(t *testing.T) {
	lan, vpn := address("2001:db8:1::2", 2), address("2001:db8:2::2", 3)
	oif := func(index uint32) []byte { return testNetlinkAttrUint32(unix.RTA_OIF, index) }
	defaults := []syscall.NetlinkMessage{
		testNetlinkRouteMessage(unix.AF_INET6, oif(2)),
		testNetlinkRouteMessage(unix.AF_INET6, oif(3), testNetlinkAttrUint32(unix.RTA_PRIORITY, 100)),
	}
	rows := slices.Clone(defaults)
	for _, dst := range []string{"::", "8000::"} {
		msg := testNetlinkSplitRouteMessage(unix.AF_INET6, dst, testRouteOpts{table: unix.RT_TABLE_MAIN},
			oif(3), testNetlinkAttrBytes(unix.RTA_SRC, netip.MustParseAddr("2001:db8:1::").AsSlice()))
		msg.Data[2] = 64
		rows = append(rows, msg)
	}
	var observer Observer
	observe := func(messages []syscall.NetlinkMessage) Snapshot {
		t.Helper()
		raw, err := linuxNetworkState(t.Context(), messages, map[int]net.Interface{2: {Index: 2}, 3: {Index: 3}},
			[]Address{lan, vpn}, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := observer.Observe(raw, time.Now())
		return snap
	}
	before, after := observe(defaults), observe(rows)
	if !slices.Equal(before.Routes(), after.Routes()) || before.EgressGenerationID() == after.EgressGenerationID() {
		t.Fatalf("expected a forwarding change without altering interface defaults: %v -> %v", before.Routes(), after.Routes())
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

func testNetlinkSplitRouteMessage(family byte, dst string, opts testRouteOpts, attrs ...[]byte) syscall.NetlinkMessage {
	if dst != "" {
		attrs = append([][]byte{testNetlinkAttrBytes(unix.RTA_DST, netip.MustParseAddr(dst).AsSlice())}, attrs...)
	}
	msg := testNetlinkRouteMessageWithOpts(family, opts, attrs...)
	msg.Data[1] = 1 // Dst_len == 1
	return msg
}

// LinuxDualStackRoutes lets tests of downstream consumers replay real parser
// output, including forwarding changes that cannot be reconstructed from Routes().
func LinuxDualStackRoutes(t *testing.T) (lan, tunnel, sourceOverride State) {
	t.Helper()
	const ethernet, vpn = 2, 3
	active := map[int]net.Interface{ethernet: {Index: ethernet}, vpn: {Index: vpn}}
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	oif := func(n uint32) []byte { return testNetlinkAttrUint32(unix.RTA_OIF, n) }
	prio := func(n uint32) []byte { return testNetlinkAttrUint32(unix.RTA_PRIORITY, n) }
	gw := func(ip string) []byte {
		return testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	messages := []syscall.NetlinkMessage{
		testNetlinkRouteMessage(unix.AF_INET, oif(ethernet), prio(100), gw("192.168.1.1")),
		testNetlinkRouteMessage(unix.AF_INET6, oif(ethernet), prio(100), gw("fe80::1")),
	}
	addrs := []Address{
		{IP: netip.MustParseAddr("192.168.1.10"), InterfaceIndex: ethernet, Class: ClassEthernet},
		{IP: netip.MustParseAddr("2001:db8:1::10"), InterfaceIndex: ethernet, Class: ClassEthernet},
		{IP: netip.MustParseAddr("fe80::10%2"), InterfaceIndex: ethernet, Class: ClassEthernet},
	}
	read := func() State {
		t.Helper()
		state, err := linuxNetworkState(t.Context(), messages, active, addrs, nil)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	lan = read()
	addrs = append(addrs,
		Address{IP: netip.MustParseAddr("10.8.0.2"), InterfaceIndex: vpn, Class: ClassVPN},
		Address{IP: netip.MustParseAddr("2001:db8:2::2"), InterfaceIndex: vpn, Class: ClassVPN},
	)
	messages = append(messages,
		testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(vpn)),
		testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(vpn)),
		testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(vpn), prio(1024)),
		testNetlinkSplitRouteMessage(unix.AF_INET6, "8000::", main, oif(vpn), prio(1024)),
	)
	tunnel = read()

	// Only traffic from the LAN prefix to the lower half moves. Neither
	// the candidate defaults nor the set of local addresses changes.
	prefix := netip.MustParsePrefix("2001:db8:1::/64")
	lower := testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(ethernet), gw("fe80::1"),
		testNetlinkAttrBytes(unix.RTA_SRC, prefix.Addr().AsSlice()))
	lower.Data[2] = byte(prefix.Bits())
	messages = append(messages, lower)
	return lan, tunnel, read()
}

func TestLinuxSplitDefaultRoutes(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{
		{Index: 1, Name: "lo", Flags: net.FlagUp | net.FlagLoopback},
		{Index: 2, Name: "eth0", Flags: net.FlagUp},
		{Index: 3, Name: "tun0", Flags: net.FlagUp | net.FlagPointToPoint},
		{Index: 4, Name: "tun1", Flags: net.FlagUp | net.FlagPointToPoint},
		{Index: 5, Name: "tun_down", Flags: net.FlagPointToPoint},
	})
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	oif := func(n uint32) []byte { return testNetlinkAttrUint32(unix.RTA_OIF, n) }
	prio := func(n uint32) []byte { return testNetlinkAttrUint32(unix.RTA_PRIORITY, n) }
	gw := func(ip string) []byte {
		return testNetlinkAttrBytes(unix.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	src := func(prefix string) (byte, []byte) {
		p := netip.MustParsePrefix(prefix)
		return byte(p.Bits()), testNetlinkAttrBytes(unix.RTA_SRC, p.Addr().AsSlice())
	}

	t.Run("complementary IPv4 and IPv6 split defaults alongside physical defaults", func(t *testing.T) {
		_, state, _ := LinuxDualStackRoutes(t)
		var obs Observer
		snap, _ := obs.Observe(state, time.Unix(1000, 0))
		want := []Route{
			{InterfaceIndex: 3, Family: 4, Metric: 0, destinationBits: 1},
			{InterfaceIndex: 2, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Metric: 100},
			{InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2"), Family: 6, Metric: 100},
			{InterfaceIndex: 3, Family: 6, Metric: 1024, destinationBits: 1},
		}
		if got := snap.Routes(); !slices.Equal(got, want) {
			t.Fatalf("Routes() = %+v, want %+v", got, want)
		}
		// tun0's global IPv6 must be visible to egressView() now that its /1 pair is recognized.
		updated := state
		updated.Addresses = slices.Clone(state.Addresses)
		for i, a := range updated.Addresses {
			if a.Class == ClassVPN && a.IP.Is6() {
				updated.Addresses[i].IP = netip.MustParseAddr("2001:db8:2::99")
			}
		}
		snap2, changed := obs.Observe(updated, time.Unix(1001, 0))
		if !changed || snap2.EgressGenerationID() != snap.EgressGenerationID()+1 {
			t.Fatalf("tun0 global IPv6 change did not advance egress generation: before=%d after=%d changed=%v",
				snap.EgressGenerationID(), snap2.EgressGenerationID(), changed)
		}
	})

	t.Run("gateway-backed pairs and link-local IPv6 zone", func(t *testing.T) {
		messages := []syscall.NetlinkMessage{
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3), gw("10.8.0.1"), prio(10)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(3), gw("10.8.0.1"), prio(50)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(3), gw("fe80::1"), prio(500)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(3), gw("fe80::1"), prio(10)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "8000::", main, oif(3), gw("fe80::1"), prio(20)),
		}
		state, err := linuxNetworkState(t.Context(), messages, active, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := (&Observer{}).Observe(state, time.Unix(1000, 0))
		want := []Route{
			{InterfaceIndex: 3, Gateway: netip.MustParseAddr("10.8.0.1"), Family: 4, Metric: 50, destinationBits: 1},
			{InterfaceIndex: 3, Gateway: netip.MustParseAddr("fe80::1%3"), Family: 6, Metric: 20, destinationBits: 1},
		}
		if got := snap.Routes(); !slices.Equal(got, want) {
			t.Fatalf("Routes() = %+v, want %+v", got, want)
		}
	})

	t.Run("incomplete, mismatched, or non-main halves are ignored", func(t *testing.T) {
		srcBitsA, srcAttrA := src("2001:db8:a::/64")
		srcBitsB, srcAttrB := src("2001:db8:b::/64")
		scopedLowerA := testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(3), srcAttrA)
		scopedLowerA.Data[2] = srcBitsA
		scopedUpperB := testNetlinkSplitRouteMessage(unix.AF_INET6, "8000::", main, oif(3), srcAttrB)
		scopedUpperB.Data[2] = srcBitsB

		messages := []syscall.NetlinkMessage{
			// Single IPv4 lower half on eth0.
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(2)),
			// Cross-interface halves (tun0 lower + tun1 upper).
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(4)),
			// Mismatched gateways on the same interface.
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(4), gw("10.9.0.1")),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(4), gw("10.9.0.2")),
			// Mismatched IPv6 source prefixes.
			scopedLowerA,
			scopedUpperB,
			// Down and loopback interfaces.
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(5)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(5)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(1)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", main, oif(1)),
			// Non-main policy table /1 pair must not enter main routes or policies.
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", testRouteOpts{table: 100}, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.0", testRouteOpts{table: 100}, oif(3)),
		}
		state, err := linuxNetworkState(t.Context(), messages, active, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Routes) != 0 {
			t.Fatalf("unexpected synthesized routes: %+v", state.Routes)
		}
	})

	t.Run("matching source-specific IPv6 split default preserves Source", func(t *testing.T) {
		srcBits, srcAttr := src("2001:db8:2::/64")
		lower := testNetlinkSplitRouteMessage(unix.AF_INET6, "::", main, oif(3), srcAttr)
		lower.Data[2] = srcBits
		upper := testNetlinkSplitRouteMessage(unix.AF_INET6, "8000::", main, oif(3), srcAttr)
		upper.Data[2] = srcBits
		state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{lower, upper}, active, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []Route{{
			Source:          netip.MustParsePrefix("2001:db8:2::/64"),
			InterfaceIndex:  3,
			Family:          6,
			destinationBits: 1,
		}}
		if !slices.Equal(state.Routes, want) {
			t.Fatalf("Routes = %+v, want %+v", state.Routes, want)
		}
	})

	t.Run("malformed and ineligible /1 routes are rejected", func(t *testing.T) {
		blackhole := testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3))
		blackhole.Data[7] = unix.RTN_BLACKHOLE
		badDefaultDst := testNetlinkRouteMessage(unix.AF_INET, testNetlinkAttrBytes(unix.RTA_DST, netip.MustParseAddr("10.0.0.0").AsSlice()), oif(3))

		cases := []syscall.NetlinkMessage{
			// Missing RTA_DST for /1.
			testNetlinkSplitRouteMessage(unix.AF_INET, "", main, oif(3)),
			// Non-canonical /1 destinations.
			testNetlinkSplitRouteMessage(unix.AF_INET, "64.0.0.0", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "128.0.0.1", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.1", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "c000::", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "8000::1", main, oif(3)),
			// Family mismatch in RTA_DST.
			testNetlinkSplitRouteMessage(unix.AF_INET, "::", main, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET6, "0.0.0.0", main, oif(3)),
			// Disallowed flags, non-unicast type, non-zero TOS, invalid gateways.
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", testRouteOpts{table: unix.RT_TABLE_MAIN, flags: unix.RTNH_F_LINKDOWN}, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", testRouteOpts{table: unix.RT_TABLE_MAIN, tos: 4}, oif(3)),
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3), gw("127.0.0.1")),
			testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3), gw("224.0.0.1")),
			blackhole,
			badDefaultDst,
		}
		for i, msg := range cases {
			entry, coverage, err := parseLinuxRoute(msg)
			if err != nil || coverage != 0 || entry.InterfaceIndex != 0 {
				t.Fatalf("case %d unexpectedly accepted: entry=%+v coverage=%d err=%v", i, entry, coverage, err)
			}
		}
		// parseLinuxDefault must continue to reject /1 halves (preserving FIB policy matching).
		half := testNetlinkSplitRouteMessage(unix.AF_INET, "0.0.0.0", main, oif(3))
		if entry, err := parseLinuxDefault(half); err != nil || entry.InterfaceIndex != 0 {
			t.Fatalf("parseLinuxDefault accepted /1 half: entry=%+v err=%v", entry, err)
		}
	})
}
