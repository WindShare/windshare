//go:build linux

package networkstate

import (
	"encoding/binary"
	"net"
	"net/netip"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type testRouteOpts struct {
	table byte
	tos   byte
	flags uint32
}

func testNetlinkRouteMessage(family byte, attrs ...[]byte) syscall.NetlinkMessage {
	return testNetlinkRouteMessageWithOpts(family, testRouteOpts{table: unix.RT_TABLE_MAIN}, attrs...)
}

func testNetlinkRouteMessageWithOpts(family byte, opts testRouteOpts, attrs ...[]byte) syscall.NetlinkMessage {
	data := make([]byte, syscall.SizeofRtMsg)
	data[0] = family
	data[1] = 0 // default route (Dst_len == 0)
	data[3] = opts.tos
	data[4] = opts.table
	data[7] = syscall.RTN_UNICAST
	binary.NativeEndian.PutUint32(data[8:12], opts.flags)
	for _, attr := range attrs {
		data = append(data, attr...)
	}
	return syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{
			Type: syscall.RTM_NEWROUTE,
			Len:  uint32(syscall.NLMSG_HDRLEN + len(data)),
		},
		Data: data,
	}
}

func testNetlinkAttrUint32(attrType uint16, value uint32) []byte {
	buf := make([]byte, 8)
	binary.NativeEndian.PutUint16(buf[0:2], 8)
	binary.NativeEndian.PutUint16(buf[2:4], attrType)
	binary.NativeEndian.PutUint32(buf[4:8], value)
	return buf
}

func testNetlinkAttrBytes(attrType uint16, value []byte) []byte {
	rawLen := 4 + len(value)
	paddedLen := (rawLen + 3) &^ 3
	buf := make([]byte, paddedLen)
	binary.NativeEndian.PutUint16(buf[0:2], uint16(rawLen))
	binary.NativeEndian.PutUint16(buf[2:4], attrType)
	copy(buf[4:], value)
	return buf
}

func TestLinuxRoutesSkipsMissingOIFAndUnsupportedFamilies(t *testing.T) {
	up := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	interfaces := []net.Interface{
		{Index: 2, Name: "eth0", Flags: up},
		{Index: 3, Name: "eth1", Flags: up},
	}
	messages := []syscall.NetlinkMessage{
		// ECMP / nexthop-group default route without top-level RTA_OIF.
		testNetlinkRouteMessage(syscall.AF_INET, testNetlinkAttrUint32(syscall.RTA_PRIORITY, 10)),
		// Explicit zero RTA_OIF must also be ignored.
		testNetlinkRouteMessage(syscall.AF_INET6, testNetlinkAttrUint32(syscall.RTA_OIF, 0)),
		// Non-IP route family must be ignored.
		testNetlinkRouteMessage(syscall.AF_UNSPEC, testNetlinkAttrUint32(syscall.RTA_OIF, 2)),
		// Valid IPv4 default route.
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 100),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{192, 168, 1, 1}),
		),
	}

	state, err := linuxNetworkState(t.Context(), messages, linuxActiveInterfaces(interfaces), nil, nil)
	got := state.Routes
	if err != nil {
		t.Fatalf("linuxRoutes error: %v", err)
	}
	want := []Route{{
		InterfaceIndex: 3,
		Gateway:        netip.MustParseAddr("192.168.1.1"),
		Family:         4,
		Metric:         100,
	}}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("linuxRoutes = %+v, want %+v", got, want)
	}
}

func TestLinuxRouteEligibility(t *testing.T) {
	active := linuxActiveInterfaces([]net.Interface{
		{Index: 1, Flags: net.FlagUp | net.FlagLoopback},
		{Index: 2, Flags: net.FlagUp},
		{Index: 3},
	})
	main := testRouteOpts{table: unix.RT_TABLE_MAIN}
	flags := func(flags uint32) testRouteOpts { return testRouteOpts{table: unix.RT_TABLE_MAIN, flags: flags} }
	gateway := func(ip string) []byte {
		return testNetlinkAttrBytes(syscall.RTA_GATEWAY, netip.MustParseAddr(ip).AsSlice())
	}
	table := func(n uint32) []byte { return testNetlinkAttrUint32(unix.RTA_TABLE, n) }
	for _, tc := range []struct {
		name  string
		opts  testRouteOpts
		index uint32
		extra []byte
		want  bool
	}{
		{"no gateway", main, 2, nil, true},
		{"onlink", flags(unix.RTNH_F_ONLINK), 2, nil, true},
		{"table override to main", testRouteOpts{table: unix.RT_TABLE_UNSPEC}, 2, table(unix.RT_TABLE_MAIN), true},
		{"unreferenced table", testRouteOpts{table: 100}, 2, nil, false},
		{"extended table", testRouteOpts{table: unix.RT_TABLE_COMPAT}, 2, table(51820), false},
		{"override from main", main, 2, table(100), false},
		{"TOS", testRouteOpts{table: unix.RT_TABLE_MAIN, tos: 0x10}, 2, nil, false},
		{"cloned", flags(unix.RTM_F_CLONED), 2, nil, false},
		{"dead", flags(unix.RTNH_F_DEAD), 2, nil, false},
		{"onlink without carrier", flags(unix.RTNH_F_LINKDOWN | unix.RTNH_F_ONLINK), 2, nil, false},
		{"loopback interface", main, 1, nil, false},
		{"down", main, 3, nil, false},
		{"unknown interface", main, 99, nil, false},
		{"loopback router", main, 2, gateway("127.0.0.1"), false},
		{"multicast router", main, 2, gateway("224.0.0.1"), false},
		{"short table attribute", main, 2, testNetlinkAttrBytes(unix.RTA_TABLE, []byte{1}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := testNetlinkRouteMessageWithOpts(syscall.AF_INET, tc.opts, testNetlinkAttrUint32(syscall.RTA_OIF, tc.index), tc.extra)
			addresses := []Address{address("192.0.2.10", 2)}
			calls := 0
			lookup := func(netip.Addr, netip.Addr, byte) (linuxDefaultRoute, error) {
				calls++
				return linuxDefaultRoute{}, nil
			}
			state, err := linuxNetworkState(t.Context(), []syscall.NetlinkMessage{message}, active, addresses, lookup)
			got := state.Routes
			if err != nil || (len(got) == 1) != tc.want || (tc.want && calls != 0) {
				t.Fatalf("routes=%v err=%v lookups=%d", got, err, calls)
			}
		})
	}
}

func testNetlinkLinkMessage(index int32, attrs ...[]byte) syscall.NetlinkMessage {
	data := make([]byte, syscall.SizeofIfInfomsg)
	binary.NativeEndian.PutUint32(data[4:8], uint32(index))
	for _, attr := range attrs {
		data = append(data, attr...)
	}
	return syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{
			Type: syscall.RTM_NEWLINK,
			Len:  uint32(syscall.NLMSG_HDRLEN + len(data)),
		},
		Data: data,
	}
}

func testNetlinkAddrMessage(index uint32, ip []byte) syscall.NetlinkMessage {
	data := make([]byte, syscall.SizeofIfAddrmsg)
	if len(ip) == 4 {
		data[0] = syscall.AF_INET
	} else {
		data[0] = syscall.AF_INET6
	}
	binary.NativeEndian.PutUint32(data[4:8], index)
	data = append(data, testNetlinkAttrBytes(syscall.IFA_LOCAL, ip)...)
	return syscall.NetlinkMessage{
		Header: syscall.NlMsghdr{
			Type: syscall.RTM_NEWADDR,
			Len:  uint32(syscall.NLMSG_HDRLEN + len(data)),
		},
		Data: data,
	}
}

func TestLinuxLinkKindsExtractsNestedInfoKind(t *testing.T) {
	const nlaFNested uint16 = 1 << 15
	const infoSlaveKind uint16 = 4

	bridgeInfo := append(
		testNetlinkAttrBytes(infoSlaveKind, []byte("bridge\x00")),
		testNetlinkAttrBytes(linuxInfoKindAttr, []byte("bridge\x00"))...,
	)
	wgInfo := testNetlinkAttrBytes(linuxInfoKindAttr, []byte("wireguard\x00"))
	// Unpadded tail attribute inside nested IFLA_LINKINFO must parse without slicing past len.
	unpaddedDummy := make([]byte, 4+len("dummy"))
	binary.NativeEndian.PutUint16(unpaddedDummy[0:2], uint16(len(unpaddedDummy)))
	binary.NativeEndian.PutUint16(unpaddedDummy[2:4], linuxInfoKindAttr)
	copy(unpaddedDummy[4:], "dummy")

	messages := []syscall.NetlinkMessage{
		// Invalid interface index is ignored.
		testNetlinkLinkMessage(0, testNetlinkAttrBytes(syscall.IFLA_LINKINFO, bridgeInfo)),
		// Physical NIC omits IFLA_LINKINFO.
		testNetlinkLinkMessage(2),
		// Docker bridge with NLA_F_NESTED bit set and preceding nested attribute.
		testNetlinkLinkMessage(3, testNetlinkAttrBytes(syscall.IFLA_LINKINFO|nlaFNested, bridgeInfo)),
		// WireGuard interface without NLA_F_NESTED bit.
		testNetlinkLinkMessage(4, testNetlinkAttrBytes(syscall.IFLA_LINKINFO, wgInfo)),
		// Kubernetes IPVS dummy interface with unpadded tail.
		testNetlinkLinkMessage(5, testNetlinkAttrBytes(syscall.IFLA_LINKINFO, unpaddedDummy)),
	}

	got, err := linuxLinkKinds(messages)
	if err != nil {
		t.Fatalf("linuxLinkKinds error: %v", err)
	}
	if _, exists := got[2]; exists {
		t.Fatalf("physical NIC should not have a link kind, got %q", got[2])
	}
	if got[3] != "bridge" || got[4] != "wireguard" || got[5] != "dummy" || len(got) != 3 {
		t.Fatalf("linuxLinkKinds = %+v, want {3:bridge 4:wireguard 5:dummy}", got)
	}
}

func TestLinuxInterfaceClass(t *testing.T) {
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	ptp := net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast

	tests := []struct {
		name  string
		flags net.Flags
		kind  string
		want  string
	}{
		{name: "physical-nic", flags: broadcast, kind: "", want: ClassUnknown},
		{name: "vlan-on-physical-nic", flags: broadcast, kind: "vlan", want: ClassUnknown},
		{name: "bond-nic", flags: broadcast, kind: "bond", want: ClassUnknown},
		{name: "team-nic", flags: broadcast, kind: "team", want: ClassUnknown},
		{name: "docker-bridge", flags: broadcast, kind: "bridge", want: ClassVirtual},
		{name: "container-veth", flags: broadcast, kind: "veth", want: ClassVirtual},
		{name: "k8s-ipvs-dummy", flags: broadcast, kind: "dummy", want: ClassVirtual},
		{name: "ovs-switch", flags: broadcast, kind: "openvswitch", want: ClassVirtual},
		{name: "tailscale-ptp-tun", flags: ptp, kind: "tun", want: ClassVPN},
		{name: "wireguard-ptp", flags: ptp, kind: "wireguard", want: ClassVPN},
		{name: "zerotier-tap-without-ptp", flags: broadcast, kind: "tun", want: ClassVPN},
		{name: "ppp-without-kind", flags: ptp, kind: "", want: ClassVPN},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := linuxInterfaceClass(tc.flags, tc.kind); got != tc.want {
				t.Fatalf("linuxInterfaceClass(%v, %q) = %q, want %q", tc.flags, tc.kind, got, tc.want)
			}
		})
	}
}

func TestLinuxAddressesClassifiesVirtualBridgesAndOverlays(t *testing.T) {
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	ptp := net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast
	interfaces := []net.Interface{
		{Index: 2, Name: "eth0", Flags: broadcast},
		{Index: 3, Name: "br-compose", Flags: broadcast},
		{Index: 4, Name: "tailscale0", Flags: ptp},
	}
	linkKinds := map[int]string{
		3: "bridge",
		4: "tun",
	}
	messages := []syscall.NetlinkMessage{
		testNetlinkAddrMessage(2, []byte{192, 168, 1, 10}),
		testNetlinkAddrMessage(3, []byte{172, 18, 0, 1}),
		testNetlinkAddrMessage(4, []byte{100, 80, 102, 46}),
	}
	for i := range messages {
		messages[i].Data[1] = 24
	}
	messages[1].Data = append(messages[1].Data, testNetlinkAttrUint32(unix.IFA_FLAGS, unix.IFA_F_NOPREFIXROUTE)...)
	messages[1].Header.Len = uint32(syscall.NLMSG_HDRLEN + len(messages[1].Data))
	got, err := linuxAddresses(messages, linuxActiveInterfaces(interfaces), linkKinds, time.Unix(1000, 0))
	if err != nil {
		t.Fatalf("linuxAddresses error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d addresses, want 3: %+v", len(got), got)
	}
	if got[0].Class != ClassUnknown || got[1].Class != ClassVirtual || got[2].Class != ClassVPN {
		t.Fatalf("classes = [%s %s %s], want [%s %s %s]", got[0].Class, got[1].Class, got[2].Class, ClassUnknown, ClassVirtual, ClassVPN)
	}
	if got[0].OnLinkPrefix != netip.MustParsePrefix("192.168.1.0/24") || got[1].OnLinkPrefix.IsValid() || got[2].OnLinkPrefix.IsValid() {
		t.Fatalf("unexpected connected prefixes: %+v", got)
	}
}
