package networkstate

import (
	"net/netip"
	"slices"
	"testing"
	"time"
)

func windowsIPv4Table(rows ...windowsForwardRow) mainTable {
	return windowsTable(rows, map[windowsAdapterMetricKey]uint32{{2, 4}: 0, {3, 4}: 0})
}

func strongHost(routeLink) bool { return false }

// A single adapter can carry different traffic for the same bound IP.
func WindowsWiFiRoutes(lower, upper string) State {
	rows := []windowsForwardRow{windowsRow(2, "0.0.0.0/0", "192.168.1.1", 10)}
	if lower != "" {
		rows = append(rows, windowsRow(2, "0.0.0.0/1", lower, 20))
	}
	if upper != "" {
		rows = append(rows, windowsRow(2, "128.0.0.0/1", upper, 20))
	}
	return windowsIPv4Table(rows...).windowsState([]Address{
		{InterfaceIndex: 2, IP: netip.MustParseAddr("192.168.1.2"), Class: ClassWiFi},
	}, strongHost)
}

// The adapter remains up when a user toggles the redirect.
func WindowsTunnelTransitions(ip netip.Addr) (off, partial, on, adjusted State) {
	addrs := []Address{
		{InterfaceIndex: 2, IP: netip.MustParseAddr("192.168.1.2"), Class: ClassWiFi},
		{InterfaceIndex: 3, IP: ip, Class: ClassVPN},
	}
	wifi := windowsRow(2, "0.0.0.0/0", "192.168.1.1", 100)
	tunnel := func(cost uint32) State {
		return windowsIPv4Table(wifi, windowsRow(3, "0.0.0.0/1", "", cost),
			windowsRow(3, "128.0.0.0/1", "", cost)).windowsState(addrs, strongHost)
	}
	return windowsIPv4Table(wifi).windowsState(addrs, strongHost),
		windowsIPv4Table(wifi, windowsRow(3, "0.0.0.0/1", "", 20)).windowsState(addrs, strongHost),
		tunnel(20), tunnel(120)
}

func TestWindowsForwardingUsesOnlyUsableSources(t *testing.T) {
	now := time.Unix(100, 0)
	lan := address("192.168.1.2", 2)
	other := address("192.168.1.2", 3)
	table := windowsIPv4Table(windowsRow(2, "0.0.0.0/0", "", 10), windowsRow(3, "0.0.0.0/0", "", 20))
	sample := func(addrs ...Address) State { return table.windowsState(addrs, strongHost) }
	baseline := normalize(sample(lan), now)
	for _, configure := range []func(*Address){
		func(a *Address) { a.Tentative = true },
		func(a *Address) { a.Deprecated = true },
		func(a *Address) { a.PreferredUntil = now },
		func(a *Address) { a.ValidUntil = now },
	} {
		duplicate := other
		configure(&duplicate)
		if !normalize(sample(lan, duplicate), now).Equivalent(baseline) {
			t.Fatalf("unusable duplicate affected the active source: %+v", duplicate)
		}
	}
	both := normalize(sample(lan, other), now)
	if both.SameForwarding(baseline) {
		t.Fatal("lost the second adapter's own exit")
	}
	both.Addresses = []Address{lan}
	if !both.SameNetwork(baseline) {
		t.Fatal("narrowing by adapter retained another interface with the same IP")
	}
}

func TestWindowsBoundAndUnboundExits(t *testing.T) {
	lan, vpn := address("192.168.1.2", 2), address("10.8.0.2", 3)
	addresses := []Address{lan, vpn}
	wifi := windowsRow(2, "0.0.0.0/0", "", 100)
	backup := windowsRow(3, "0.0.0.0/0", "", 200)
	lower := windowsRow(3, "0.0.0.0/1", "", 200)
	upper := windowsRow(3, "128.0.0.0/1", "", 200)
	var observer Observer
	observe := func(table mainTable, send func(routeLink) bool) Snapshot {
		snap, _ := observer.Observe(table.windowsState(addresses, send), time.Now())
		return snap
	}
	base := observe(windowsIPv4Table(wifi, backup), strongHost)
	partial := observe(windowsIPv4Table(wifi, backup, lower), strongHost)
	full := windowsIPv4Table(wifi, backup, lower, upper)
	redirect := observe(full, strongHost)
	if !slices.Equal(base.Routes(), partial.Routes()) || len(redirect.Routes()) != 2 {
		t.Fatal("one half granted a candidate or a complete pair retained a shadowed default")
	}
	for _, pair := range [][2]Snapshot{{base, partial}, {partial, redirect}} {
		before, after := pair[0], pair[1]
		if before.EgressGenerationID() == after.EgressGenerationID() ||
			!before.State().SameBindings(after.State()) || after.State().GainsExit(before.State(), lan.IP) {
			t.Fatal("a global redirect must refresh egress without moving a bound socket")
		}
	}
	probes := make(map[routeLink]int)
	weak := observe(full, func(link routeLink) bool {
		probes[link]++
		return link.index == vpn.InterfaceIndex
	})
	if len(probes) != 2 || probes[lan.link()] != 1 || probes[vpn.link()] != 1 {
		t.Fatalf("expected one send policy probe per competing link, got %v", probes)
	}
	before, after := redirect.State(), weak.State()
	if !slices.Equal(before.Routes, after.Routes) || !slices.Equal(before.unboundForwarding(), after.unboundForwarding()) ||
		after.SameSourceBindings(before, lan.IP) || !after.GainsExit(before, lan.IP) ||
		!after.SameSourceBindings(before, vpn.IP) {
		t.Fatal("weak-host send should let the tunnel compete for the Wi-Fi source only")
	}
}

func TestWindowsHalfChangesHopWithoutChangingRank(t *testing.T) {
	addr := address("10.8.0.2", 3)
	var observer Observer
	observe := func(cost uint32) Snapshot {
		table := windowsIPv4Table(
			windowsRow(3, "0.0.0.0/1", "10.8.0.1", cost),
			windowsRow(3, "128.0.0.0/1", "10.8.0.1", 60),
			windowsRow(3, "0.0.0.0/1", "10.8.0.3", 20),
			windowsRow(3, "128.0.0.0/1", "10.8.0.3", 80),
		)
		state := table.windowsState([]Address{addr}, func(routeLink) bool {
			t.Fatal("single interface does not need a send policy lookup")
			return false
		})
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	before, after := observe(10), observe(30)
	if !slices.Equal(before.Routes(), after.Routes()) || !before.State().SameGatewayInputs(after.State()) ||
		before.EgressGenerationID() == after.EgressGenerationID() || !after.State().GainsExit(before.State(), addr.IP) {
		t.Fatal("the lower half changed next hop without affecting the maximum costs")
	}
}

func WindowsSplitWithBackup() (original, backup, repriced State) {
	addresses := []Address{address("192.168.1.2", 2), address("192.168.2.2", 3)}
	observe := func(upperCost uint32, extra ...windowsForwardRow) State {
		rows := []windowsForwardRow{
			windowsRow(2, "0.0.0.0/1", "192.168.1.1", 10),
			windowsRow(2, "128.0.0.0/1", "192.168.1.253", upperCost),
			windowsRow(3, "0.0.0.0/1", "192.168.2.1", 50),
			windowsRow(3, "128.0.0.0/1", "192.168.2.1", 50),
		}
		return windowsIPv4Table(append(rows, extra...)...).windowsState(addresses, strongHost)
	}
	spare := []windowsForwardRow{
		windowsRow(2, "0.0.0.0/1", "192.168.1.254", 200),
		windowsRow(2, "128.0.0.0/1", "192.168.1.254", 200),
	}
	return observe(20), observe(20, spare...), observe(80, spare...)
}

func TestWindowsSplitRankingPreservesEquivalentExits(t *testing.T) {
	var observer Observer
	observe := func(rows ...windowsForwardRow) Snapshot {
		state := windowsIPv4Table(rows...).windowsState([]Address{address("192.168.1.2", 2)}, strongHost)
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	plain := observe(windowsRow(2, "0.0.0.0/0", "192.168.1.1", 10))
	lower := windowsRow(2, "0.0.0.0/1", "192.168.1.1", 20)
	upper := windowsRow(2, "128.0.0.0/1", "192.168.1.1", 20)
	split := observe(lower, upper)
	if split.GenerationID() == plain.GenerationID() || split.EgressGenerationID() != plain.EgressGenerationID() {
		t.Fatal("a different cost on the same gateway should only refresh candidate ranking")
	}
	tie := windowsRow(2, "0.0.0.0/1", "192.168.1.253", 20)
	first, second := observe(lower, tie, upper), observe(tie, lower, upper)
	if first.GenerationID() != second.GenerationID() {
		t.Fatal("equal-cost route enumeration order changed the network observation")
	}
}

func TestWindowsBackupRankDoesNotReplaceEgress(t *testing.T) {
	addresses := []Address{address("192.168.1.2", 2), address("192.168.2.2", 3)}
	var observer Observer
	observe := func(cost uint32) Snapshot {
		table := windowsIPv4Table(
			windowsRow(2, "0.0.0.0/1", "192.168.1.1", 10),
			windowsRow(2, "128.0.0.0/1", "192.168.1.1", 100),
			windowsRow(2, "128.0.0.0/1", "192.168.1.253", cost),
			windowsRow(3, "0.0.0.0/1", "192.168.2.1", 5),
			windowsRow(3, "128.0.0.0/1", "192.168.2.1", 5),
		)
		// Both sources still forward through interface 3.
		snap, _ := observer.Observe(table.windowsState(addresses, func(routeLink) bool { return true }), time.Now())
		return snap
	}
	a, b := observe(120), observe(60)
	if a.GenerationID() == b.GenerationID() || a.EgressGenerationID() != b.EgressGenerationID() {
		t.Fatalf("only the cost of the backup link changed: %d/%d -> %d/%d",
			a.GenerationID(), a.EgressGenerationID(), b.GenerationID(), b.EgressGenerationID())
	}
}

func WindowsShadowedGateway() (withDefault, withoutDefault State) {
	addresses := []Address{address("10.8.0.2", 3)}
	lower := windowsRow(3, "0.0.0.0/1", "10.8.0.1", 20)
	upper := windowsRow(3, "128.0.0.0/1", "10.8.0.1", 20)
	backup := windowsRow(3, "0.0.0.0/0", "10.8.0.3", 10)
	return windowsIPv4Table(lower, upper, backup).windowsState(addresses, strongHost),
		windowsIPv4Table(lower, upper).windowsState(addresses, strongHost)
}

func WindowsSplitGateways(ip string) State {
	table := windowsTable([]windowsForwardRow{
		windowsRow(2, "::/0", "fe80::1", 10),
		windowsRow(2, "::/1", "fe80::2", 20),
		windowsRow(2, "8000::/1", "fe80::3", 30),
	}, map[windowsAdapterMetricKey]uint32{{2, 6}: 0})
	return table.windowsState([]Address{address(ip, 2)}, strongHost)
}

func WindowsIPv6Withdrawal() (ordinary, split, lowerOnly, localOnly State) {
	local := address("2001:db8:2::1", 2)
	local.OnLinkPrefix = netip.MustParsePrefix("2001:db8:2::/64")
	state := func(rows ...windowsForwardRow) State {
		table := windowsTable(rows, map[windowsAdapterMetricKey]uint32{{2, 6}: 0})
		return table.windowsState([]Address{local}, strongHost)
	}
	lower := windowsRow(2, "::/1", "fe80::2", 20)
	upper := windowsRow(2, "8000::/1", "fe80::3", 30)
	return state(windowsRow(2, "::/0", "fe80::1", 10)), state(lower, upper), state(lower), state()
}
