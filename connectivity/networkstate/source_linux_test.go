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

	got, err := linuxRoutes(messages, interfaces)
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

func TestLinuxRoutesFiltersNonMainTablesFlagsAndInactiveInterfaces(t *testing.T) {
	up := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	down := net.FlagBroadcast | net.FlagMulticast
	loopback := net.FlagUp | net.FlagLoopback | net.FlagRunning
	interfaces := []net.Interface{
		{Index: 1, Name: "lo", Flags: loopback},
		{Index: 2, Name: "eth0", Flags: up},
		{Index: 3, Name: "eth1", Flags: up},
		{Index: 4, Name: "eth2", Flags: down},
	}

	fe80Gateway := netip.MustParseAddr("fe80::1").As16()
	multicastGateway := []byte{224, 0, 0, 1}

	messages := []syscall.NetlinkMessage{
		// Policy routing table <= 255 (table 100, metric 0).
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: 100},
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(unix.RTA_TABLE, 100),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{10, 20, 0, 1}),
		),
		// Extended policy routing table > 255 (table 51820 via RTA_TABLE with RT_TABLE_COMPAT).
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_COMPAT},
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(unix.RTA_TABLE, 51820),
		),
		// RTA_TABLE overriding rtm_table=RT_TABLE_MAIN.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_MAIN},
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(unix.RTA_TABLE, 200),
		),
		// TOS-specific route in main table.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_MAIN, tos: 0x10},
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 20),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{10, 20, 0, 254}),
		),
		// Cloned route.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_MAIN, flags: unix.RTM_F_CLONED},
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
		),
		// Dead nexthop route.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_MAIN, flags: unix.RTNH_F_DEAD},
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
		),
		// Linkdown (NO-CARRIER) route with onlink flag.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_MAIN, flags: unix.RTNH_F_LINKDOWN | unix.RTNH_F_ONLINK},
			testNetlinkAttrUint32(syscall.RTA_OIF, 3),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 50),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{10, 30, 0, 1}),
		),
		// Loopback interface default route.
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 1),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 10),
		),
		// Administratively down interface default route.
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 4),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 10),
		),
		// Unknown interface index.
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 99),
		),
		// Loopback and multicast gateways.
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{127, 0, 0, 1}),
		),
		testNetlinkRouteMessage(
			syscall.AF_INET,
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, multicastGateway),
		),
		// Valid main-table IPv4 route with onlink flag (allowed) and RTA_TABLE=RT_TABLE_MAIN.
		testNetlinkRouteMessageWithOpts(
			syscall.AF_INET,
			testRouteOpts{table: unix.RT_TABLE_UNSPEC, flags: unix.RTNH_F_ONLINK},
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 100),
			testNetlinkAttrUint32(unix.RTA_TABLE, unix.RT_TABLE_MAIN),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, []byte{192, 168, 1, 1}),
		),
		// Valid main-table IPv6 route with link-local gateway.
		testNetlinkRouteMessage(
			syscall.AF_INET6,
			testNetlinkAttrUint32(syscall.RTA_OIF, 2),
			testNetlinkAttrUint32(syscall.RTA_PRIORITY, 100),
			testNetlinkAttrBytes(syscall.RTA_GATEWAY, fe80Gateway[:]),
		),
	}

	got, err := linuxRoutes(messages, interfaces)
	if err != nil {
		t.Fatalf("linuxRoutes error: %v", err)
	}
	want := []Route{
		{
			InterfaceIndex: 2,
			Gateway:        netip.MustParseAddr("192.168.1.1"),
			Family:         4,
			Metric:         100,
		},
		{
			InterfaceIndex: 2,
			Gateway:        netip.MustParseAddr("fe80::1%2"),
			Family:         6,
			Metric:         100,
		},
	}
	if len(got) != len(want) {
		t.Fatalf("linuxRoutes returned %d routes (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("linuxRoutes[%d] = %+v, want %+v", i, got[i], want[i])
		}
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
	got, err := linuxAddresses(messages, interfaces, linkKinds, time.Unix(1000, 0))
	if err != nil {
		t.Fatalf("linuxAddresses error: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d addresses, want 3: %+v", len(got), got)
	}
	if got[0].Class != ClassUnknown || got[1].Class != ClassVirtual || got[2].Class != ClassVPN {
		t.Fatalf("classes = [%s %s %s], want [%s %s %s]", got[0].Class, got[1].Class, got[2].Class, ClassUnknown, ClassVirtual, ClassVPN)
	}
}
