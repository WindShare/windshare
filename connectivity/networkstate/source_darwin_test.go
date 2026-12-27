//go:build darwin

package networkstate

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

func testDarwinIfInfoMessage(index uint16, name string, rawFlags uint32, ifType byte) []byte {
	const (
		ifMsghdrLen = 0x70
		ifmExtOff   = 16
		linkHdrLen  = 8
	)
	dlLen := linkHdrLen + len(name)
	dlPadded := (dlLen + 3) &^ 3
	total := ifMsghdrLen + dlPadded
	buf := make([]byte, total)
	binary.NativeEndian.PutUint16(buf[0:2], uint16(total))
	buf[2] = unix.RTM_VERSION
	buf[3] = unix.RTM_IFINFO
	binary.NativeEndian.PutUint32(buf[4:8], unix.RTA_IFP)
	binary.NativeEndian.PutUint32(buf[8:12], rawFlags)
	binary.NativeEndian.PutUint16(buf[12:14], index)
	buf[ifmExtOff] = ifType
	binary.NativeEndian.PutUint32(buf[ifmExtOff+8:ifmExtOff+12], 1500)

	dl := buf[ifMsghdrLen:]
	dl[0] = byte(dlLen)
	dl[1] = unix.AF_LINK
	binary.NativeEndian.PutUint16(dl[2:4], index)
	dl[4] = ifType
	dl[5] = byte(len(name))
	copy(dl[linkHdrLen:], name)
	return buf
}

func TestDarwinIoctlLayouts(t *testing.T) {
	var ifreq darwinIfreq
	if got := unsafe.Sizeof(ifreq); got != 32 {
		t.Fatalf("sizeof(darwinIfreq) = %d, want 32", got)
	}
	if got := unsafe.Offsetof(ifreq.FunctionalType); got != 16 {
		t.Fatalf("offsetof(darwinIfreq.FunctionalType) = %d, want 16", got)
	}

	var in6 darwinIn6Ifreq
	if got := unsafe.Sizeof(in6); got != darwinIn6IfreqSize {
		t.Fatalf("sizeof(darwinIn6Ifreq) = %d, want %d", got, darwinIn6IfreqSize)
	}
	if got := unsafe.Alignof(in6); got != 8 {
		t.Fatalf("alignof(darwinIn6Ifreq) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(in6.Data); got != 16 {
		t.Fatalf("offsetof(darwinIn6Ifreq.Data) = %d, want 16", got)
	}

	// Verify the IOCPARM_MASK size bits encoded in SIOCGIFAFLAG_IN6 and
	// SIOCGIFALIFETIME_IN6 match sizeof(darwinIn6Ifreq).
	for _, tc := range []struct {
		name string
		req  uint
	}{
		{name: "SIOCGIFAFLAG_IN6", req: darwinSIOCGIFAFLAGIN6},
		{name: "SIOCGIFALIFETIME_IN6", req: darwinSIOCGIFALIFETIMEIN6},
	} {
		encodedSize := uintptr((tc.req >> 16) & 0x1fff)
		if encodedSize != unsafe.Sizeof(in6) {
			t.Fatalf("%s encoded size = %d, want %d", tc.name, encodedSize, unsafe.Sizeof(in6))
		}
	}
}

func TestDarwinIn6IfreqEncodeAndDecode(t *testing.T) {
	ip := netip.MustParseAddr("fe80::1%4")
	req := prepareDarwinIn6Ifreq("averylonginterfacename0", ip)
	if req.Name[unix.IFNAMSIZ-1] != 0 {
		t.Fatal("interface name in darwinIn6Ifreq must stay NUL-terminated")
	}
	if req.Data[0] != darwinSockaddrIn6Size {
		t.Fatalf("sin6_len = %d, want %d", req.Data[0], darwinSockaddrIn6Size)
	}
	if req.Data[1] != unix.AF_INET6 {
		t.Fatalf("sin6_family = %d, want %d", req.Data[1], unix.AF_INET6)
	}
	wantBytes := ip.As16()
	if !slices.Equal(req.Data[8:24], wantBytes[:]) {
		t.Fatalf("sin6_addr = %x, want %x", req.Data[8:24], wantBytes)
	}
	if got := binary.NativeEndian.Uint32(req.Data[24:28]); got != 0 {
		t.Fatalf("sin6_scope_id = %d, want 0", got)
	}

	var flagsReq darwinIn6Ifreq
	binary.NativeEndian.PutUint32(flagsReq.Data[0:4], darwinIn6IFFDeprecated|darwinIn6IFFTentative|darwinIn6IFFCLAT46)
	if got := parseDarwinIn6Flags(&flagsReq); got != darwinIn6IFFDeprecated|darwinIn6IFFTentative|darwinIn6IFFCLAT46 {
		t.Fatalf("parseDarwinIn6Flags = 0x%x, want 0x%x", got, darwinIn6IFFDeprecated|darwinIn6IFFTentative|darwinIn6IFFCLAT46)
	}

	if got := darwinIPv6MetaFromFlags(0x0040 | 0x0080); got != (darwinIPv6Meta{}) {
		t.Fatalf("normal AUTOCONF|TEMPORARY flags produced %+v, want zero meta", got)
	}
	if got := darwinIPv6MetaFromFlags(darwinIn6IFFAnycast); !got.anycast || got.clat46 || got.tentative || got.deprecated {
		t.Fatalf("anycast flags produced %+v", got)
	}
	if got := darwinIPv6MetaFromFlags(darwinIn6IFFCLAT46); !got.clat46 || got.anycast || got.tentative || got.deprecated {
		t.Fatalf("clat46 flags produced %+v", got)
	}
	if got := darwinIPv6MetaFromFlags(darwinIn6IFFDuplicated | darwinIn6IFFDetached); !got.tentative || !got.deprecated {
		t.Fatalf("duplicated|detached flags produced %+v, want tentative and deprecated", got)
	}

	var finiteReq darwinIn6Ifreq
	binary.NativeEndian.PutUint64(finiteReq.Data[0:8], uint64(2000))
	binary.NativeEndian.PutUint64(finiteReq.Data[8:16], uint64(1500))
	binary.NativeEndian.PutUint32(finiteReq.Data[16:20], 3600)
	binary.NativeEndian.PutUint32(finiteReq.Data[20:24], 1800)
	pref, valid := parseDarwinIn6Lifetime(&finiteReq)
	if !pref.Equal(time.Unix(1500, 0)) || !valid.Equal(time.Unix(2000, 0)) {
		t.Fatalf("finite lifetimes = (%v, %v), want (%v, %v)", pref, valid, time.Unix(1500, 0), time.Unix(2000, 0))
	}

	var infiniteReq darwinIn6Ifreq
	binary.NativeEndian.PutUint64(infiniteReq.Data[0:8], uint64(2000))
	binary.NativeEndian.PutUint64(infiniteReq.Data[8:16], 0)
	binary.NativeEndian.PutUint32(infiniteReq.Data[16:20], darwinIn6InfiniteLifetime)
	binary.NativeEndian.PutUint32(infiniteReq.Data[20:24], 600)
	pref, valid = parseDarwinIn6Lifetime(&infiniteReq)
	if !pref.IsZero() || !valid.IsZero() {
		t.Fatalf("infinite/zero lifetimes = (%v, %v), want zero times", pref, valid)
	}
}

func TestDarwinInterfaceClass(t *testing.T) {
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	ptp := net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast

	tests := []struct {
		name           string
		flags          net.Flags
		ifType         int
		functionalType uint32
		want           string
		wantProbe      bool
	}{
		{name: "wifi-en0", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeWiFiInfra, want: ClassWiFi, wantProbe: true},
		{name: "wired-ethernet", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeWired, want: ClassEthernet, wantProbe: true},
		{name: "ether-unknown-functional", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeUnknown, want: ClassUnknown, wantProbe: true},
		{name: "vlan-wired", flags: broadcast, ifType: unix.IFT_L2VLAN, functionalType: darwinFunctionalTypeWired, want: ClassEthernet, wantProbe: true},
		{name: "bond-lag", flags: broadcast, ifType: unix.IFT_IEEE8023ADLAG, functionalType: darwinFunctionalTypeUnknown, want: ClassUnknown, wantProbe: true},
		{name: "cellular-pdp", flags: broadcast, ifType: unix.IFT_CELLULAR, functionalType: darwinFunctionalTypeCellular, want: ClassUnknown, wantProbe: true},
		{name: "virtual-bridge", flags: broadcast, ifType: unix.IFT_BRIDGE, functionalType: darwinFunctionalTypeWired, want: ClassVirtual, wantProbe: false},
		{name: "apple-awdl", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeWiFiAWDL, want: ClassVirtual, wantProbe: true},
		{name: "apple-intcoproc", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeIntCoproc, want: ClassVirtual, wantProbe: true},
		{name: "apple-companionlink", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeCompanionLink, want: ClassVirtual, wantProbe: true},
		{name: "apple-management", flags: broadcast, ifType: unix.IFT_ETHER, functionalType: darwinFunctionalTypeManagement, want: ClassVirtual, wantProbe: true},
		{name: "packet-tap", flags: broadcast, ifType: unix.IFT_PKTAP, functionalType: darwinFunctionalTypeUnknown, want: ClassVirtual, wantProbe: false},
		{name: "utun-ptp-delegated-wifi", flags: ptp, ifType: unix.IFT_OTHER, functionalType: darwinFunctionalTypeWiFiInfra, want: ClassVPN, wantProbe: false},
		{name: "gif-tunnel", flags: broadcast, ifType: unix.IFT_GIF, functionalType: darwinFunctionalTypeUnknown, want: ClassVPN, wantProbe: false},
		{name: "stf-tunnel", flags: broadcast, ifType: unix.IFT_STF, functionalType: darwinFunctionalTypeUnknown, want: ClassVPN, wantProbe: false},
		{name: "ppp-tunnel", flags: broadcast, ifType: unix.IFT_PPP, functionalType: darwinFunctionalTypeUnknown, want: ClassVPN, wantProbe: false},
		{name: "prop-virtual", flags: broadcast, ifType: unix.IFT_PROPVIRTUAL, functionalType: darwinFunctionalTypeUnknown, want: ClassVPN, wantProbe: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := darwinNeedsFunctionalTypeProbe(tc.flags, tc.ifType); got != tc.wantProbe {
				t.Fatalf("darwinNeedsFunctionalTypeProbe(%v, 0x%x) = %v, want %v", tc.flags, tc.ifType, got, tc.wantProbe)
			}
			if got := darwinInterfaceClass(tc.flags, tc.ifType, tc.functionalType); got != tc.want {
				t.Fatalf("darwinInterfaceClass(%v, 0x%x, %d) = %q, want %q", tc.flags, tc.ifType, tc.functionalType, got, tc.want)
			}
		})
	}
}

func TestDarwinInterfacesFromSyntheticRIB(t *testing.T) {
	upBroadcast := uint32(unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_BROADCAST | unix.IFF_MULTICAST)
	upLoopback := uint32(unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_LOOPBACK)
	downBroadcast := uint32(unix.IFF_BROADCAST | unix.IFF_MULTICAST)
	upPtP := uint32(unix.IFF_UP | unix.IFF_RUNNING | unix.IFF_POINTOPOINT | unix.IFF_MULTICAST)

	var rib []byte
	rib = append(rib, testDarwinIfInfoMessage(1, "lo0", upLoopback, unix.IFT_LOOP)...)
	rib = append(rib, testDarwinIfInfoMessage(4, "en0", upBroadcast, unix.IFT_ETHER)...)
	rib = append(rib, testDarwinIfInfoMessage(5, "en5", downBroadcast, unix.IFT_ETHER)...)
	rib = append(rib, testDarwinIfInfoMessage(8, "bridge100", upBroadcast, unix.IFT_BRIDGE)...)
	rib = append(rib, testDarwinIfInfoMessage(14, "utun4", upPtP, unix.IFT_OTHER)...)

	msgs, err := route.ParseRIB(route.RIBTypeInterface, rib)
	if err != nil {
		t.Fatalf("ParseRIB(RIBTypeInterface) error: %v", err)
	}

	var probed []string
	got := darwinInterfaces(msgs, func(ifName string) (uint32, bool) {
		probed = append(probed, ifName)
		if ifName == "en0" {
			return darwinFunctionalTypeWiFiInfra, true
		}
		return darwinFunctionalTypeUnknown, false
	})

	if len(got) != 3 {
		t.Fatalf("got %d active interfaces, want 3: %+v", len(got), got)
	}
	if _, exists := got[1]; exists {
		t.Fatal("loopback lo0 must be excluded")
	}
	if _, exists := got[5]; exists {
		t.Fatal("down interface en5 must be excluded")
	}
	if got[4].class != ClassWiFi || got[8].class != ClassVirtual || got[14].class != ClassVPN {
		t.Fatalf("classes = {4:%s 8:%s 14:%s}, want {4:wifi 8:virtual 14:vpn}", got[4].class, got[8].class, got[14].class)
	}
	if !slices.Equal(probed, []string{"en0"}) {
		t.Fatalf("functionalType probed = %v, want [en0] (bridge and utun must skip probe)", probed)
	}
}

func TestDarwinRoutes(t *testing.T) {
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	ptp := net.FlagUp | net.FlagRunning | net.FlagPointToPoint | net.FlagMulticast
	active := map[int]darwinInterface{
		4:  {index: 4, name: "en0", flags: broadcast, class: ClassWiFi},
		5:  {index: 5, name: "en5", flags: broadcast, class: ClassEthernet},
		7:  {index: 7, name: "bridge0", flags: broadcast, class: ClassVirtual},
		8:  {index: 8, name: "bridge100", flags: broadcast, class: ClassVirtual},
		14: {index: 14, name: "utun4", flags: ptp, class: ClassVPN},
	}

	v4Zero := &route.Inet4Addr{}
	v6Zero := &route.Inet6Addr{}
	v4HalfMask := &route.Inet4Addr{IP: [4]byte{128, 0, 0, 0}}
	v6HalfMask := &route.Inet6Addr{IP: [16]byte{0x80}}

	messages := []route.Message{
		// Scoped IPv4 default on en0 followed by global default for the same gateway:
		// deduplicates to one global route.
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{192, 168, 1, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{192, 168, 1, 1}},
				unix.RTAX_NETMASK: nil,
			},
		},
		// Interface-scoped secondary IPv4 default on en5 stays secondary.
		&route.RouteMessage{
			Index: 5,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{10, 0, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		// Routed Thunderbolt/Ethernet bridge (bridge0) with a real gateway is kept.
		&route.RouteMessage{
			Index: 7,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_STATIC,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{10, 10, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		// Global IPv6 default on en0 with link-local gateway gets zone "%4".
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::1").As16()},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// Real interface-scoped IPv6 default on secondary en5 stays secondary.
		&route.RouteMessage{
			Index: 5,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::2").As16()},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// macOS scoped IPv6 placeholder on idle utun (fe80::%utun4, UGcIg) is skipped.
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_CLONING | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::").As16(), ZoneID: 14},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// Link-local subnet-router anycast (fe80::) on a non-tunnel interface is skipped.
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_CLONING,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::").As16(), ZoneID: 4},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// Global full-tunnel IPv6 VPN with synthetic fe80:: gateway is kept as a
		// direct interface-routed default with Gateway cleared (never PCP-probed).
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_CLONING,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::").As16(), ZoneID: 14},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// Direct global interface-routed VPN default (no RTF_GATEWAY; index via LinkAddr).
		&route.RouteMessage{
			Index: 0,
			Flags: unix.RTF_UP | unix.RTF_CLONING,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 14, Name: "utun4"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		// Interface-scoped link-cloning routes on VM/container bridges (default link#8
		// UCSIg bridge100 from OrbStack/UTM/Multipass/Internet Sharing), Ethernet, and
		// idle utun interfaces are NOT default gateways and must be skipped.
		&route.RouteMessage{
			Index: 8,
			Flags: unix.RTF_UP | unix.RTF_CLONING | unix.RTF_STATIC | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 8, Name: "bridge100"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 8,
			Flags: unix.RTF_UP | unix.RTF_CLONING | unix.RTF_STATIC,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 8, Name: "bridge100"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_CLONING | unix.RTF_STATIC | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 4, Name: "en0"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_CLONING | unix.RTF_STATIC | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 14, Name: "utun4"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		// Unpaired /1 routes must not contribute a default across families.
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{10, 8, 0, 1}},
				unix.RTAX_NETMASK: v4HalfMask,
			},
		},
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::2").As16()},
				unix.RTAX_NETMASK: v6HalfMask,
			},
		},
		// Blackhole, reject, host, down, error, and inactive-interface routes are skipped.
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_BLACKHOLE,
			Addrs: []route.Addr{unix.RTAX_DST: v4Zero, unix.RTAX_NETMASK: v4Zero},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_REJECT,
			Addrs: []route.Addr{unix.RTAX_DST: v4Zero, unix.RTAX_NETMASK: v4Zero},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_HOST,
			Addrs: []route.Addr{unix.RTAX_DST: v4Zero},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_GATEWAY, // RTF_UP unset
			Addrs: []route.Addr{unix.RTAX_DST: v4Zero, unix.RTAX_NETMASK: v4Zero},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP,
			Err:   errors.New("route error"),
			Addrs: []route.Addr{unix.RTAX_DST: v4Zero, unix.RTAX_NETMASK: v4Zero},
		},
		&route.RouteMessage{
			Index: 1, // loopback/inactive interface
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{127, 0, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		// Loopback and multicast gateways on active interfaces (including global
		// tunnels) are never valid default routers and must not fall back to
		// interface-routed tunnel defaults.
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{127, 0, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("::1").As16()},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		&route.RouteMessage{
			Index: 14,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{127, 0, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.Inet4Addr{IP: [4]byte{224, 0, 0, 1}},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
	}

	got := darwinRoutes(messages, active)
	want := []Route{
		{InterfaceIndex: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Family: 4, Scope: ScopeGlobal},
		{InterfaceIndex: 5, Gateway: netip.MustParseAddr("10.0.0.1"), Family: 4, Scope: ScopeInterface},
		{InterfaceIndex: 7, Gateway: netip.MustParseAddr("10.10.0.1"), Family: 4, Scope: ScopeGlobal},
		{InterfaceIndex: 4, Gateway: netip.MustParseAddr("fe80::1%4"), Family: 6, Scope: ScopeGlobal},
		{InterfaceIndex: 5, Gateway: netip.MustParseAddr("fe80::2%5"), Family: 6, Scope: ScopeInterface},
		{InterfaceIndex: 14, Family: 6, Scope: ScopeGlobal},
		{InterfaceIndex: 14, Family: 4, Scope: ScopeGlobal},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("darwinRoutes = %+v, want %+v", got, want)
	}
	if got := darwinRoutes(messages, nil); len(got) != 0 {
		t.Fatalf("darwinRoutes(messages, nil) = %+v, want empty", got)
	}
}

func TestDarwinAddressesAndNormalization(t *testing.T) {
	now := time.Unix(10_000, 0)
	broadcast := net.FlagUp | net.FlagRunning | net.FlagBroadcast | net.FlagMulticast
	interfaces := map[int]darwinInterface{
		4: {index: 4, name: "en0", flags: broadcast, class: ClassWiFi},
		7: {index: 7, name: "bridge0", flags: broadcast, class: ClassVirtual},
		8: {index: 8, name: "bridge100", flags: broadcast, class: ClassVirtual},
	}

	goodGUA := netip.MustParseAddr("240e:390::10")
	deprecatedGUA := netip.MustParseAddr("240e:390::11")
	tentativeGUA := netip.MustParseAddr("240e:390::12")
	expiredGUA := netip.MustParseAddr("240e:390::13")
	anycastGUA := netip.MustParseAddr("240e:390::14")
	vanishedGUA := netip.MustParseAddr("240e:390::15")
	clat46GUA := netip.MustParseAddr("240e:390::16")
	routedBridgeGUA := netip.MustParseAddr("240e:390::20")
	unroutedBridgeGUA := netip.MustParseAddr("240e:390::30")
	linkLocal := netip.MustParseAddr("fe80::abcd")

	addrMsg := func(index int, addr route.Addr) *route.InterfaceAddrMessage {
		addrs := make([]route.Addr, unix.RTAX_MAX)
		addrs[unix.RTAX_IFA] = addr
		return &route.InterfaceAddrMessage{Index: index, Addrs: addrs}
	}
	wifi := addrMsg(4, &route.Inet4Addr{IP: [4]byte{192, 168, 1, 20}})
	wifi.Addrs[unix.RTAX_NETMASK] = &route.Inet4Addr{IP: [4]byte{255, 255, 255, 0}}

	messages := []route.Message{
		// Inactive interface address is ignored.
		addrMsg(1, &route.Inet4Addr{IP: [4]byte{127, 0, 0, 1}}),
		// Loopback IP on active interface is ignored.
		addrMsg(4, &route.Inet4Addr{IP: [4]byte{127, 0, 0, 2}}),
		wifi,
		addrMsg(4, &route.Inet6Addr{IP: goodGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: deprecatedGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: tentativeGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: expiredGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: anycastGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: vanishedGUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: clat46GUA.As16()}),
		addrMsg(4, &route.Inet6Addr{IP: linkLocal.As16()}),
		// Routed Thunderbolt/Ethernet bridge (bridge0) keeps IPv4 and routed public IPv6.
		addrMsg(7, &route.Inet4Addr{IP: [4]byte{10, 10, 0, 5}}),
		addrMsg(7, &route.Inet6Addr{IP: routedBridgeGUA.As16()}),
		// Peers on bridge100 can still use both addresses without a default route.
		addrMsg(8, &route.Inet4Addr{IP: [4]byte{192, 168, 64, 1}}),
		addrMsg(8, &route.Inet6Addr{IP: unroutedBridgeGUA.As16()}),
	}

	probe := func(_ string, ip netip.Addr) (darwinIPv6Meta, bool) {
		switch ip {
		case goodGUA, routedBridgeGUA, unroutedBridgeGUA:
			return darwinIPv6Meta{
				preferredUntil: now.Add(time.Hour),
				validUntil:     now.Add(2 * time.Hour),
			}, true
		case deprecatedGUA:
			return darwinIPv6Meta{deprecated: true}, true
		case tentativeGUA:
			return darwinIPv6Meta{tentative: true}, true
		case expiredGUA:
			return darwinIPv6Meta{
				preferredUntil: now.Add(-time.Minute),
				validUntil:     now.Add(time.Hour),
			}, true
		case anycastGUA:
			return darwinIPv6Meta{anycast: true}, true
		case clat46GUA:
			return darwinIPv6Meta{clat46: true}, true
		case vanishedGUA:
			return darwinIPv6Meta{}, false
		default:
			return darwinIPv6Meta{}, true
		}
	}

	rawAddresses := darwinAddresses(messages, interfaces, probe)
	if rawAddresses[0].OnLinkPrefix != netip.MustParsePrefix("192.168.1.0/24") {
		t.Fatal("missing connected route", rawAddresses[0])
	}
	v4Zero := &route.Inet4Addr{}
	v6Zero := &route.Inet6Addr{}
	routes := darwinRoutes([]route.Message{
		&route.RouteMessage{
			Index: 4,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::1").As16()},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		&route.RouteMessage{
			Index: 7,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::1").As16()},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
		// Scoped bridge100 UCSIg link-cloning route must not make bridge100 routed.
		&route.RouteMessage{
			Index: 8,
			Flags: unix.RTF_UP | unix.RTF_CLONING | unix.RTF_STATIC | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v4Zero,
				unix.RTAX_GATEWAY: &route.LinkAddr{Index: 8, Name: "bridge100"},
				unix.RTAX_NETMASK: v4Zero,
			},
		},
		&route.RouteMessage{
			Index: 8,
			Flags: unix.RTF_UP | unix.RTF_GATEWAY | unix.RTF_CLONING | unix.RTF_IFSCOPE,
			Addrs: []route.Addr{
				unix.RTAX_DST:     v6Zero,
				unix.RTAX_GATEWAY: &route.Inet6Addr{IP: netip.MustParseAddr("fe80::").As16(), ZoneID: 8},
				unix.RTAX_NETMASK: v6Zero,
			},
		},
	}, interfaces)

	normalized := normalize(State{Addresses: rawAddresses, Routes: routes}, now)
	for _, r := range normalized.Routes {
		if r.InterfaceIndex == 8 {
			t.Fatalf("bridge100 placeholder/cloning route leaked into normalized.Routes: %+v", normalized.Routes)
		}
	}
	gotIPs := make([]netip.Addr, 0, len(normalized.Addresses))
	for _, addr := range normalized.Addresses {
		gotIPs = append(gotIPs, addr.IP)
	}
	wantIPs := []netip.Addr{
		netip.MustParseAddr("192.168.1.20"),
		goodGUA,
		netip.MustParseAddr("fe80::abcd%4"),
		netip.MustParseAddr("10.10.0.5"),
		routedBridgeGUA,
		netip.MustParseAddr("192.168.64.1"),
		unroutedBridgeGUA,
	}
	if !slices.Equal(gotIPs, wantIPs) {
		t.Fatalf("normalized IPs = %v, want %v", gotIPs, wantIPs)
	}
}

func TestDarwinSystemSourceSnapshotLive(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (SystemSource{}).Snapshot(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("Snapshot(canceled) err = %v, want context.Canceled", err)
	}

	state, err := (SystemSource{}).Snapshot(context.Background())
	if err != nil {
		t.Fatalf("SystemSource.Snapshot() error: %v", err)
	}

	validClasses := map[string]bool{
		ClassEthernet: true,
		ClassWiFi:     true,
		ClassVPN:      true,
		ClassVirtual:  true,
		ClassUnknown:  true,
	}
	t.Logf("darwin live snapshot: %d addresses, %d routes", len(state.Addresses), len(state.Routes))

	prober := newDarwinSocketProber()
	defer prober.Close()
	if prober.ifFD < 0 || prober.v6FD < 0 {
		t.Fatalf("newDarwinSocketProber() failed to open IPv6 socket: ifFD=%d v6FD=%d", prober.ifFD, prober.v6FD)
	}

	ipv6IoctlVerified := 0
	functionalIoctlVerified := 0
	probedFunctional := make(map[string]bool)
	for _, addr := range state.Addresses {
		t.Logf("addr iface=%s(%d) class=%s ip=%s tentative=%t deprecated=%t pref=%v valid=%v",
			addr.InterfaceName, addr.InterfaceIndex, addr.Class, addr.IP, addr.Tentative, addr.Deprecated, addr.PreferredUntil, addr.ValidUntil)
		if !addr.IP.IsValid() || addr.IP.IsLoopback() {
			t.Fatalf("unexpected address in snapshot: %+v", addr)
		}
		if addr.InterfaceIndex <= 0 || addr.InterfaceName == "" {
			t.Fatalf("missing interface identity in address: %+v", addr)
		}
		if !validClasses[addr.Class] {
			t.Fatalf("invalid interface class %q in address: %+v", addr.Class, addr)
		}
		if addr.IP.Is6() && addr.IP.IsLinkLocalUnicast() && addr.IP.Zone() != strconv.Itoa(addr.InterfaceIndex) {
			t.Fatalf("link-local IPv6 zone = %q, want %q (%+v)", addr.IP.Zone(), strconv.Itoa(addr.InterfaceIndex), addr)
		}
		// Explicitly verify libSystem ioctls succeed on live kernel addresses so
		// ABI/struct drift cannot be masked by fail-open fallbacks.
		if addr.IP.Is6() {
			_, flagsErr := prober.queryIPv6Flags(addr.InterfaceName, addr.IP)
			if flagsErr != nil && !isDarwinVanishedAddrErr(flagsErr) {
				t.Fatalf("SIOCGIFAFLAG_IN6(%s, %s) error: %v", addr.InterfaceName, addr.IP, flagsErr)
			}
			_, _, lifetimeErr := prober.queryIPv6Lifetime(addr.InterfaceName, addr.IP)
			if lifetimeErr != nil && !isDarwinVanishedAddrErr(lifetimeErr) {
				t.Fatalf("SIOCGIFALIFETIME_IN6(%s, %s) error: %v", addr.InterfaceName, addr.IP, lifetimeErr)
			}
			if flagsErr == nil && lifetimeErr == nil {
				ipv6IoctlVerified++
			}
		}
		if !probedFunctional[addr.InterfaceName] {
			probedFunctional[addr.InterfaceName] = true
			_, err := prober.queryFunctionalType(addr.InterfaceName)
			if err != nil && !isDarwinVanishedAddrErr(err) {
				t.Fatalf("SIOCGIFFUNCTIONALTYPE(%s) error: %v", addr.InterfaceName, err)
			}
			if err == nil {
				functionalIoctlVerified++
			}
		}
	}
	if ipv6IoctlVerified == 0 {
		t.Fatal("expected at least one live IPv6 address to verify SIOCGIFAFLAG_IN6 and SIOCGIFALIFETIME_IN6")
	}
	if functionalIoctlVerified == 0 {
		t.Fatal("expected at least one live interface to verify SIOCGIFFUNCTIONALTYPE")
	}

	for _, r := range state.Routes {
		t.Logf("route iface=%d family=%d scope=%d bits=%d gw=%v", r.InterfaceIndex, r.Family, r.Scope, r.destinationBits, r.Gateway)
		if r.InterfaceIndex <= 0 || (r.Family != 4 && r.Family != 6) {
			t.Fatalf("invalid route in snapshot: %+v", r)
		}
		if (r.Scope != ScopeGlobal && r.Scope != ScopeInterface) || r.destinationBits > 1 || r.Metric != 0 {
			t.Fatalf("unexpected Darwin default: %+v", r)
		}
		if r.Gateway.IsValid() && r.Gateway.WithZone("") == darwinLinkLocalAnycastGateway {
			t.Fatalf("synthetic link-local anycast gateway leaked into snapshot routes: %+v", r)
		}
	}
}
