package networkstate

import (
	"net/netip"
	"testing"

	"golang.org/x/sys/windows"
)

func TestWindowsDestinationRoute(t *testing.T) {
	if NewWatcher(WatcherConfig{}).PathLookup() == nil {
		t.Fatal("system watcher has no destination lookup")
	}
	for _, tc := range []struct{ source, target, router string }{
		{"192.168.1.2", "192.168.1.3", "192.168.1.253"},
		{"2001:db8::2", "2001:db8::3", "fe80::1"},
	} {
		path := BoundPath{netip.MustParseAddr(tc.source), netip.MustParseAddr(tc.target)}
		src := windowsRouteAddress(path.Source)
		router := netip.MustParseAddr(tc.router)
		var row windows.MibIpForwardRow2
		row.InterfaceIndex, row.ValidLifetime = 7, 3600
		row.DestinationPrefix.Prefix = windowsRouteAddress(path.Destination)
		row.DestinationPrefix.PrefixLength = uint8(path.Destination.BitLen())
		row.NextHop = windowsRouteAddress(router)
		if router.Is6() {
			router = router.WithZone("7")
		}
		index, hop, err := windowsPathHop(path, &src, &row)
		if err != nil || index != 7 || hop != router {
			t.Fatalf("lost host route: index=%d hop=%v err=%v", index, hop, err)
		}
		row.NextHop = windowsRouteAddress(netip.IPv4Unspecified())
		if path.Source.Is6() {
			row.NextHop = windowsRouteAddress(netip.IPv6Unspecified())
		}
		if _, hop, err := windowsPathHop(path, &src, &row); err != nil || hop.IsValid() {
			t.Fatalf("on-link host route: hop=%v err=%v", hop, err)
		}
		if _, _, err := windowsPathHop(path, &row.DestinationPrefix.Prefix, &row); err == nil {
			t.Fatal("accepted another source's route")
		}
		row.DestinationPrefix.Prefix = src
		if _, _, err := windowsPathHop(path, &src, &row); err == nil {
			t.Fatal("accepted another destination's route")
		}
	}
}
