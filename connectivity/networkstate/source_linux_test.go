//go:build linux

package networkstate

import (
	"encoding/binary"
	"net/netip"
	"syscall"
	"testing"
)

func testNetlinkRouteMessage(family byte, attrs ...[]byte) syscall.NetlinkMessage {
	data := make([]byte, syscall.SizeofRtMsg)
	data[0] = family
	data[1] = 0 // default route (Dst_len == 0)
	data[7] = syscall.RTN_UNICAST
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

	got, err := linuxRoutes(messages)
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
