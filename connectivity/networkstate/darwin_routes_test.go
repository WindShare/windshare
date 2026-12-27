package networkstate

import (
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestDarwinRoutePrefix(t *testing.T) {
	for _, tc := range []struct {
		dst, mask string
		want      routeCoverage
	}{
		{"0.0.0.0", "", defaultPrefix},
		{"::", "::", defaultPrefix},
		{"0.0.0.0", "128.0.0.0", lowerHalf},
		{"128.0.0.0", "128.0.0.0", upperHalf},
		{"::", "8000::", lowerHalf},
		{"8000::", "8000::", upperHalf},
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
	c.add(tunnel, false, lowerHalf)
	c.add(tunnel, false, lowerHalf)
	c.add(tunnel, true, upperHalf)
	c.add(v6, false, upperHalf)
	c.add(other, false, upperHalf)
	c.add(router, false, lowerHalf)
	c.add(alternate, false, upperHalf)
	if got := c.state(nil).Routes; len(got) != 0 {
		t.Fatalf("unrelated halves yielded defaults: %v", got)
	}

	c.add(tunnel, true, defaultPrefix)
	c.add(tunnel, false, defaultPrefix)
	c.add(tunnel, false, upperHalf)
	c.add(v6, false, lowerHalf)
	c.add(router, false, defaultPrefix)
	c.add(alternate, false, lowerHalf)
	want := []Route{
		{InterfaceIndex: 14, Family: 4, Scope: ScopeGlobal, destinationBits: 1},
		{InterfaceIndex: 14, Family: 6, Scope: ScopeGlobal, destinationBits: 1},
		{InterfaceIndex: 14, Family: 4, Gateway: alternate.gateway, Scope: ScopeGlobal, destinationBits: 1},
	}
	if got := c.state(nil).Routes; !slices.Equal(got, want) {
		t.Fatalf("defaults = %v, want %v", got, want)
	}
}

func TestDarwinSplitPreservesUplinkChanges(t *testing.T) {
	wifi := darwinRouteKey{family: 4, index: 4, gateway: netip.MustParseAddr("192.168.4.1")}
	wired := darwinRouteKey{family: 4, index: 5, gateway: netip.MustParseAddr("192.168.5.1")}
	vpn := darwinRouteKey{family: 4, index: 14}
	state := func(primary darwinRouteKey) State {
		var c darwinRouteCollector
		c.add(wifi, wifi != primary, defaultPrefix)
		c.add(wired, wired != primary, defaultPrefix)
		c.add(vpn, false, upperHalf)
		c.add(vpn, false, lowerHalf)
		return c.state(nil)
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
			r[0].ComparePreference(r[1]) >= 0 || r[1].ComparePreference(r[2]) >= 0 {
			t.Fatalf("primary=%d: routes=%v", primary, r)
		}
	}
	check(before, wired.index)
	check(after, wifi.index)
}

func TestDarwinSplitCoverageRequiresConsistentScope(t *testing.T) {
	source := address("2001:db8:1::10", 2)
	key := func(gateway string) darwinRouteKey {
		return darwinRouteKey{family: 6, index: source.InterfaceIndex, gateway: netip.MustParseAddr(gateway)}
	}
	var c darwinRouteCollector
	c.add(key("fe80::1%2"), false, lowerHalf)
	c.add(key("fe80::2%2"), true, upperHalf)
	if routes := c.state([]Address{source}).CandidateRoutes(); len(routes) != 0 {
		t.Fatal("mixed scopes cannot form a public exit", routes)
	}
	backup := key("fe80::3%2")
	c.add(backup, true, defaultPrefix)
	partial := c.state([]Address{source})
	if len(partial.Routes) != 1 || partial.Routes[0].Gateway != backup.gateway || len(partial.egressView().Addresses) != 1 {
		t.Fatalf("mixed halves displaced the scoped IPv6 default: %+v", partial)
	}
	c.add(key("fe80::2%2"), false, upperHalf)
	c.add(backup, false, defaultPrefix)
	s := c.state([]Address{source})
	if len(s.Routes) != 0 || len(s.egressView().Addresses) != 1 {
		t.Fatalf("expected full global coverage with no eligible gateway, got %+v", s)
	}
}

func TestDarwinScopedHalvesStaySecondary(t *testing.T) {
	key := darwinRouteKey{family: 4, index: 5, gateway: netip.MustParseAddr("10.0.0.1")}
	var c darwinRouteCollector
	c.add(key, true, lowerHalf)
	c.add(key, true, upperHalf)
	scoped := c.state(nil)
	if got := scoped.Routes; len(got) != 1 || got[0].Scope != ScopeInterface || got[0].destinationBits != 1 {
		t.Fatalf("scoped pair: %v", got)
	}
	c.add(key, false, defaultPrefix)
	global := c.state(nil)
	if got := global.Routes; len(got) != 1 || got[0].Scope != ScopeGlobal || got[0].destinationBits != 0 {
		t.Fatalf("duplicate scoped and global routes: %v", got)
	}
	if global.Routes[0].ComparePreference(scoped.Routes[0]) >= 0 || !global.SameBindings(scoped) {
		t.Fatal("a stronger default on the same router should only change preference for new allocations")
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

func TestDarwinScopeAndCoverageWakeEgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wifi := darwinRouteKey{family: 4, index: 4, gateway: netip.MustParseAddr("192.168.4.1")}
		vpn := darwinRouteKey{family: 4, index: 14}
		state := func(scoped bool, coverage routeCoverage, tunnel bool) State {
			var c darwinRouteCollector
			c.add(wifi, scoped, coverage)
			if tunnel {
				c.add(vpn, false, splitDefault)
			}
			return c.state([]Address{address("192.168.4.2", wifi.index)})
		}
		source := &fakeSource{state: state(false, defaultPrefix, false)}
		watcher := NewWatcher(WatcherConfig{Source: source, Interval: time.Hour})
		defer watcher.Close()
		var wakes int
		go watcher.WatchEgress(t.Context(), func() { wakes++ })
		synctest.Wait()

		settle := func(next State, wantWakes int) {
			t.Helper()
			source.state = next
			for range 2 {
				time.Sleep(DefaultPollInterval)
				if _, _, err := watcher.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			if wakes != wantWakes {
				t.Fatalf("routes %v: got %d egress wakes, want %d", next.Routes, wakes, wantWakes)
			}
		}
		settle(state(true, defaultPrefix, false), 1)
		settle(state(false, defaultPrefix, false), 2)
		settle(state(false, splitDefault, false), 3)
		settle(state(true, splitDefault, false), 4)
		settle(state(true, defaultPrefix, false), 5)
		settle(state(true, defaultPrefix, true), 6)
		settle(state(false, defaultPrefix, true), 7)
		settle(state(false, defaultPrefix, true), 7)
	})
}
