package networkstate

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

func TestDarwinRoutePrefix(t *testing.T) {
	for _, tc := range []struct {
		dst, mask string
		want      darwinCoverage
	}{
		{"0.0.0.0", "", darwinDefault},
		{"::", "::", darwinDefault},
		{"0.0.0.0", "128.0.0.0", darwinLowerHalf},
		{"128.0.0.0", "128.0.0.0", darwinUpperHalf},
		{"::", "8000::", darwinLowerHalf},
		{"8000::", "8000::", darwinUpperHalf},
		{"::", "0.0.0.0", 0},
		{"::ffff:0.0.0.0", "::", 0},
		{"128.0.0.0", "", 0},
		{"0.0.0.0", "192.0.0.0", 0},
		{"::", "8000::1", 0},
		{"128.0.0.1", "128.0.0.0", 0},
	} {
		var mask netip.Addr
		if tc.mask != "" {
			mask = netip.MustParseAddr(tc.mask)
		}
		if got := darwinRoutePrefix(netip.MustParseAddr(tc.dst), mask); got != tc.want {
			t.Errorf("dst=%s mask=%s: got %d, want %d", tc.dst, tc.mask, got, tc.want)
		}
	}
}

func TestDarwinSplitDefaultIdentity(t *testing.T) {
	tunnel := darwinRouteKey{family: 4, index: 14}
	v6 := darwinRouteKey{family: 6, index: 14}
	other := darwinRouteKey{family: 4, index: 15}
	router := darwinRouteKey{family: 4, index: 14, gateway: netip.MustParseAddr("10.8.0.1")}
	alternate := darwinRouteKey{family: 4, index: 14, gateway: netip.MustParseAddr("10.8.0.2")}
	var c darwinRouteCollector
	c.add(tunnel, false, darwinLowerHalf)
	c.add(tunnel, false, darwinLowerHalf)
	c.add(tunnel, true, darwinUpperHalf)
	c.add(v6, false, darwinUpperHalf)
	c.add(other, false, darwinUpperHalf)
	c.add(router, false, darwinLowerHalf)
	c.add(alternate, false, darwinUpperHalf)
	if got := c.defaults(); len(got) != 0 {
		t.Fatalf("unrelated halves yielded defaults: %v", got)
	}

	c.add(tunnel, true, darwinDefault)
	c.add(tunnel, false, darwinDefault)
	c.add(tunnel, false, darwinUpperHalf)
	c.add(v6, false, darwinLowerHalf)
	c.add(router, false, darwinDefault)
	c.add(alternate, false, darwinLowerHalf)
	want := []Route{
		{InterfaceIndex: 14, Family: 4, Metric: darwinRouteMetricSplit},
		{InterfaceIndex: 14, Family: 6, Metric: darwinRouteMetricSplit},
		{InterfaceIndex: 14, Family: 4, Gateway: router.gateway, Metric: darwinRouteMetricGlobal},
		{InterfaceIndex: 14, Family: 4, Gateway: alternate.gateway, Metric: darwinRouteMetricSplit},
	}
	if got := c.defaults(); !slices.Equal(got, want) {
		t.Fatalf("defaults = %v, want %v", got, want)
	}
}

func TestDarwinSplitPreservesUplinkChanges(t *testing.T) {
	wifi := darwinRouteKey{family: 4, index: 4, gateway: netip.MustParseAddr("192.168.4.1")}
	wired := darwinRouteKey{family: 4, index: 5, gateway: netip.MustParseAddr("192.168.5.1")}
	vpn := darwinRouteKey{family: 4, index: 14}
	state := func(primary darwinRouteKey) State {
		var c darwinRouteCollector
		c.add(wifi, wifi != primary, darwinDefault)
		c.add(wired, wired != primary, darwinDefault)
		c.add(vpn, false, darwinUpperHalf)
		c.add(vpn, false, darwinLowerHalf)
		return State{Routes: c.defaults()}
	}
	var observer Observer
	now := time.Unix(1, 0)
	before, _ := observer.Observe(state(wired), now)
	after, changed := observer.Observe(state(wifi), now.Add(time.Second))
	if !changed || before.EgressGenerationID() == after.EgressGenerationID() {
		t.Fatal("split default obscured the change of physical uplink")
	}
	check := func(s Snapshot, primary int) {
		t.Helper()
		r := s.Routes()
		if len(r) != 3 || r[0].InterfaceIndex != vpn.index || r[1].InterfaceIndex != primary ||
			r[0].Metric >= r[1].Metric || r[1].Metric >= r[2].Metric {
			t.Fatalf("primary=%d: routes=%v", primary, r)
		}
	}
	check(before, wired.index)
	check(after, wifi.index)
}

func TestDarwinScopedHalvesStaySecondary(t *testing.T) {
	key := darwinRouteKey{family: 4, index: 5, gateway: netip.MustParseAddr("10.0.0.1")}
	var c darwinRouteCollector
	c.add(key, true, darwinLowerHalf)
	c.add(key, true, darwinUpperHalf)
	if got := c.defaults(); len(got) != 1 || got[0].Metric != darwinRouteMetricScoped {
		t.Fatalf("scoped pair: %v", got)
	}
	c.add(key, false, darwinDefault)
	if got := c.defaults(); len(got) != 1 || got[0].Metric != darwinRouteMetricGlobal {
		t.Fatalf("duplicate scoped and global routes: %v", got)
	}
}

func TestDarwinTunnelNextHop(t *testing.T) {
	for _, gw := range []netip.Addr{{}, netip.MustParseAddr("fe80::%14")} {
		if _, ok := darwinNormalizeRouteGateway(gw, gw.IsValid(), false); ok {
			t.Fatalf("scoped placeholder accepted: %v", gw)
		}
		if got, ok := darwinNormalizeRouteGateway(gw, gw.IsValid(), true); !ok || got.IsValid() {
			t.Fatalf("global tunnel default with %v: %v, %t", gw, got, ok)
		}
	}
}
