package networkstate

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

func DarwinSplitRoutes(lower, upper, fallback string) State {
	local := address("192.168.1.9", 2)
	local.OnLinkPrefix = netip.MustParsePrefix("192.168.1.0/24")
	var c darwinRouteCollector
	add := func(gateway string, prefix routeCoverage) {
		if gateway != "" {
			c.add(darwinRouteKey{4, local.InterfaceIndex, netip.MustParseAddr(gateway)}, false, prefix)
		}
	}
	add(lower, lowerHalf)
	add(upper, upperHalf)
	add(fallback, defaultPrefix)
	return c.state([]Address{local})
}

func TestDarwinSplitSeparatesForwardingFromGatewayGrants(t *testing.T) {
	const a, b, backup = "192.168.1.1", "192.168.1.2", "192.168.1.3"
	var observer Observer
	observe := func(lower, upper, fallback string) (Snapshot, bool) {
		return observer.Observe(DarwinSplitRoutes(lower, upper, fallback), time.Now())
	}
	before, _ := observe(a, b, backup)
	if _, changed := observe(a, b, ""); changed {
		t.Fatal("a fully shadowed default affected the observation")
	}
	after, changed := observe(b, a, "")
	prev, next := before.State(), after.State()
	if !changed || before.EgressGenerationID() == after.EgressGenerationID() ||
		prev.SameForwarding(next) || !next.GainsExit(prev, prev.Addresses[0].IP) {
		t.Fatal("swapping the same routers between halves must publish a new exit")
	}
	if !prev.SameGatewayInputs(next) || len(next.Routes) != 0 || len(next.CandidateRoutes()) != 1 ||
		!slices.Equal(prev.CandidateRoutes(), next.CandidateRoutes()) {
		t.Fatal("a change in forwarding created a mapping grant or changed public coverage")
	}
	partial, _ := observe(b, "", backup)
	redirect, changed := observe(a, "", backup)
	if !changed || partial.EgressGenerationID() == redirect.EgressGenerationID() ||
		!partial.State().SameGatewayInputs(redirect.State()) {
		t.Fatal("a single /1 over a default can redirect traffic without changing the grant")
	}
}

func TestDarwinGlobalSplitShadowsOnlySameLinkScopedDefault(t *testing.T) {
	wifi, wired := address("192.168.1.9", 2), address("192.168.2.9", 3)
	backup := darwinRouteKey{4, wifi.InterfaceIndex, netip.MustParseAddr("192.168.1.253")}
	other := darwinRouteKey{4, wired.InterfaceIndex, netip.MustParseAddr("192.168.2.1")}
	var routes darwinRouteCollector
	routes.add(other, true, defaultPrefix)
	routes.add(darwinRouteKey{4, wifi.InterfaceIndex, netip.MustParseAddr("192.168.1.1")}, false, lowerHalf)
	routes.add(darwinRouteKey{4, wifi.InterfaceIndex, netip.MustParseAddr("192.168.1.254")}, false, upperHalf)

	var observer Observer
	observe := func() (Snapshot, bool) {
		return observer.Observe(routes.state([]Address{wifi, wired}), time.Now())
	}
	observe()
	routes.add(backup, true, defaultPrefix)
	snap, changed := observe()
	s := snap.State()
	if len(s.Routes) != 1 || s.Routes[0].Gateway != other.gateway {
		t.Fatalf("only the independent wired router should allow mapping: %v", s.Routes)
	}
	if !slices.ContainsFunc(s.CandidateRoutes(), func(r Route) bool {
		return r.AppliesTo(wifi.InterfaceIndex, wifi.IP) && r.Scope == ScopeGlobal && !r.Gateway.IsValid()
	}) {
		t.Fatal("the two Wi-Fi routers must still provide public ICE coverage")
	}
	if changed {
		t.Fatal("adding a fully shadowed scoped default published a network change")
	}
}

func TestDarwinBoundScopeAndSpecificity(t *testing.T) {
	local := address("2001:db8:1::2", 2)
	key := func(ip string) darwinRouteKey {
		return darwinRouteKey{6, local.InterfaceIndex, netip.MustParseAddr(ip)}
	}
	a, b, c := key("fe80::1%2"), key("fe80::2%2"), key("fe80::3%2")
	lower := BoundPath{local.IP, netip.MustParseAddr("2001:db8:2::1")}
	upper := BoundPath{local.IP, netip.MustParseAddr("fd00::1")}
	var routes darwinRouteCollector
	sample := func() State {
		return normalize(routes.state([]Address{local}), time.Time{})
	}
	routes.add(a, true, defaultPrefix)
	base := sample()
	routes.add(b, false, lowerHalf)
	global := sample()
	if compareObservedPath(base, global, lower) != PathChanged || compareObservedPath(base, global, upper) != PathPreserved {
		t.Fatal("a scoped default obscured a more specific global route on the same link")
	}
	routes.add(c, true, lowerHalf)
	scoped := sample()
	if compareObservedPath(global, scoped, lower) != PathChanged || compareObservedPath(global, scoped, upper) != PathPreserved ||
		!slices.Equal(global.unboundForwarding(), scoped.unboundForwarding()) {
		t.Fatal("an interface-specific /1 must only override the matching bound half")
	}
	routes.add(b, true, lowerHalf)
	tied := sample()
	if compareObservedPath(scoped, tied, lower) != PathUnconfirmed || compareObservedPath(scoped, tied, upper) != PathPreserved {
		t.Fatal("an ambiguous next hop must not certify a path or affect the other half")
	}
}

func TestDarwinTunnelWithoutSourceOnlyChangesUnboundExit(t *testing.T) {
	wifi := address("192.168.1.9", 2)
	router := darwinRouteKey{4, wifi.InterfaceIndex, netip.MustParseAddr("192.168.1.1")}
	tunnel := darwinRouteKey{family: 4, index: 14}
	var observer Observer
	observe := func(routes darwinRouteCollector) (Snapshot, bool) {
		return observer.Observe(routes.state([]Address{wifi}), time.Now())
	}
	var routes darwinRouteCollector
	routes.add(router, false, defaultPrefix)
	before, _ := observe(routes)
	routes.add(tunnel, false, lowerHalf)
	after, changed := observe(routes)
	if !changed || before.EgressGenerationID() == after.EgressGenerationID() ||
		!before.State().SameBindings(after.State()) || !slices.Equal(before.Routes(), after.Routes()) {
		t.Fatal("a global /1 must wake egress without revoking the Wi-Fi socket")
	}
	var reordered darwinRouteCollector
	reordered.add(tunnel, false, lowerHalf)
	reordered.add(router, false, defaultPrefix)
	reordered.add(tunnel, false, lowerHalf)
	if _, changed := observe(reordered); changed {
		t.Fatal("RIB order and duplicate rows must not publish a network change")
	}
}
