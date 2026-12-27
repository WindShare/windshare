package networkstate

import (
	"net"
	"slices"
	"testing"

	"golang.org/x/net/route"
	"golang.org/x/sys/unix"
)

func darwinRoutes(messages []route.Message, interfaces map[int]darwinInterface) []Route {
	c := collectDarwinRoutes(messages, interfaces)
	return c.state(nil).Routes
}

func TestDarwinSplitRouteMessages(t *testing.T) {
	const index = 14
	active := map[int]darwinInterface{index: {index: index, flags: net.FlagUp | net.FlagPointToPoint}}
	half := func(dst, mask route.Addr, flags int) route.Message {
		return &route.RouteMessage{Flags: flags, Addrs: []route.Addr{
			unix.RTAX_DST: dst, unix.RTAX_NETMASK: mask,
			unix.RTAX_GATEWAY: &route.LinkAddr{Index: index},
		}}
	}
	const up = unix.RTF_UP | unix.RTF_STATIC
	mask4 := &route.Inet4Addr{IP: [4]byte{0x80}}
	mask6 := &route.Inet6Addr{IP: [16]byte{0x80}}
	lower := half(&route.Inet4Addr{}, mask4, up)
	for _, flags := range []int{unix.RTF_STATIC, up | unix.RTF_REJECT, up | unix.RTF_IFSCOPE, up | unix.RTF_HOST} {
		if got := darwinRoutes([]route.Message{lower, half(mask4, mask4, flags)}, active); len(got) != 0 {
			t.Fatalf("ineligible flags %#x completed a split: %v", flags, got)
		}
	}
	messages := []route.Message{
		lower, half(mask4, mask4, up),
		half(mask6, mask6, up), half(&route.Inet6Addr{}, mask6, up),
	}
	want := []Route{
		{InterfaceIndex: index, Family: 4, Scope: ScopeGlobal, destinationBits: 1},
		{InterfaceIndex: index, Family: 6, Scope: ScopeGlobal, destinationBits: 1},
	}
	if got := darwinRoutes(messages, active); !slices.Equal(got, want) {
		t.Fatalf("tunnel defaults = %v, want %v", got, want)
	}
	if got := darwinRoutes(messages, nil); len(got) != 0 {
		t.Fatalf("inactive interface yielded defaults: %v", got)
	}
}
