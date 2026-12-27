package networkstate

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"
	"time"
)

func address(ip string, index int) Address {
	return Address{IP: netip.MustParseAddr(ip), InterfaceIndex: index, Class: "ethernet"}
}
func TestNormalizedImmutableGenerations(t *testing.T) {
	now := time.Unix(1000, 0)
	state := State{Addresses: []Address{address("192.168.1.2", 2), address("10.0.0.2", 1), address("192.168.1.2", 2)}, Routes: []Route{{InterfaceIndex: 2, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Metric: 10}, {InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("10.0.0.1"), Metric: 5}}}
	observer := Observer{Debounce: time.Second}
	first, changed := observer.Observe(state, now)
	if !changed || first.GenerationID() != 1 || len(first.LocalAddresses()) != 2 {
		t.Fatal(first)
	}
	state.Addresses[0].Class = "vpn"
	if first.Addresses()[1].Class != "ethernet" {
		t.Fatal("input mutation")
	}
	output := first.Addresses()
	output[0].Class = "vpn"
	if first.Addresses()[0].Class != "ethernet" {
		t.Fatal("output mutation")
	}
	state.Addresses[0].Class = "ethernet"
	slices.Reverse(state.Addresses)
	slices.Reverse(state.Routes)
	if _, changed = observer.Observe(state, now); changed {
		t.Fatal("ordering created generation")
	}
	state.Routes[0].Metric++
	if _, changed = observer.Observe(state, now); changed {
		t.Fatal("debounce")
	}
	next, changed := observer.Observe(state, now.Add(time.Second))
	if !changed || next.GenerationID() != 2 {
		t.Fatal("route change not observed")
	}
	state.ResumeSequence++
	_, _ = observer.Observe(state, now.Add(2*time.Second))
	resumed, changed := observer.Observe(state, now.Add(3*time.Second))
	if !changed || resumed.GenerationID() != 3 {
		t.Fatal("resume not observed")
	}
}
func TestIPv6SuitabilityAndLifetimes(t *testing.T) {
	now := time.Unix(1000, 0)
	good := address("2606:4700::1", 2)
	good.PreferredUntil = now.Add(time.Minute)
	good.ValidUntil = now.Add(2 * time.Minute)
	deprecated := address("2606:4700::2", 2)
	deprecated.Deprecated = true
	tentative := address("2606:4700::3", 2)
	tentative.Tentative = true
	expired := address("2606:4700::4", 2)
	expired.ValidUntil = now
	unrouted := address("2606:4700::5", 3)
	state := State{Addresses: []Address{good, deprecated, tentative, expired, unrouted, address("127.0.0.1", 1), address("::1", 1), address("fd00::1", 3), address("fe80::1%2", 2), address("::", 2), address("ff02::1", 2)}, Routes: []Route{{InterfaceIndex: 2, Family: 6}}}
	observer := Observer{}
	first, _ := observer.Observe(state, now)
	if len(first.Addresses()) != 4 || !slices.Contains(first.LocalAddresses(), unrouted.IP) {
		t.Fatalf("%+v", first.Addresses())
	}
	state.Addresses[0].PreferredUntil = now.Add(59 * time.Second)
	if _, changed := observer.Observe(state, now.Add(time.Second)); changed {
		t.Fatal("countdown caused generation churn")
	}
	second, changed := observer.Observe(state, now.Add(time.Minute))
	if !changed || len(second.Addresses()) != 3 || slices.Contains(second.LocalAddresses(), good.IP) {
		t.Fatal("expired IPv6 remained")
	}
}

func TestNormalizeDropsRoutesWithoutValidInterfaceOrFamily(t *testing.T) {
	now := time.Unix(1000, 0)
	state := State{
		Addresses: []Address{
			address("2606:4700::1", 0),
			address("2606:4700::2", 2),
			address("192.168.1.10", 2),
		},
		Routes: []Route{
			{InterfaceIndex: 0, Family: 6, Metric: 1},
			{InterfaceIndex: -1, Family: 4, Metric: 1},
			{InterfaceIndex: 2, Family: 0, Metric: 1},
			{InterfaceIndex: 2, Family: 4, Gateway: netip.MustParseAddr("::ffff:192.168.1.1"), Metric: 10},
			{InterfaceIndex: 2, Family: 6, Metric: 20},
		},
	}
	observer := Observer{}
	snapshot, changed := observer.Observe(state, now)
	if !changed {
		t.Fatal("expected initial snapshot")
	}
	wantRoutes := []Route{
		{InterfaceIndex: 2, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1"), Metric: 10},
		{InterfaceIndex: 2, Family: 6, Metric: 20},
	}
	if got := snapshot.Routes(); !slices.Equal(got, wantRoutes) {
		t.Fatalf("normalized routes = %+v, want %+v", got, wantRoutes)
	}
	wantIPs := []netip.Addr{
		netip.MustParseAddr("192.168.1.10"),
		netip.MustParseAddr("2606:4700::2"),
	}
	if got := snapshot.LocalAddresses(); !slices.Equal(got, wantIPs) {
		t.Fatalf("normalized addresses = %v, want %v", got, wantIPs)
	}
}

type fakeSource struct {
	state State
	err   error
}

func (s *fakeSource) Snapshot(context.Context) (State, error) { return s.state, s.err }
func TestMonitorResumeAndErrors(t *testing.T) {
	source := &fakeSource{state: State{Addresses: []Address{address("10.0.0.2", 1)}}}
	monitor := NewMonitor(source, time.Nanosecond)
	now := time.Unix(1000, 0)
	if _, changed, err := monitor.Poll(context.Background(), now); err != nil || !changed {
		t.Fatal(err)
	}
	if _, changed, err := monitor.Poll(context.Background(), now.Add(ResumeGap+time.Second)); err != nil || changed {
		t.Fatal("resume debounce")
	}
	next, changed, err := monitor.Poll(context.Background(), now.Add(ResumeGap+2*time.Second))
	if err != nil || !changed || next.GenerationID() != 2 {
		t.Fatal("resume")
	}
	source.err = errors.New("snapshot unavailable")
	if snapshot, changed, err := monitor.Poll(context.Background(), now); err == nil || changed || snapshot.GenerationID() != 2 {
		t.Fatal("failed read changed generation")
	}
	if NewMonitor(nil, 0) == nil {
		t.Fatal("default monitor")
	}
}
func TestSystemSourceReadOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (SystemSource{}).Snapshot(ctx); err == nil {
		t.Fatal("cancelled snapshot")
	}
	state, err := (SystemSource{}).Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range state.Addresses {
		if entry.IP.IsLoopback() {
			t.Fatalf("system snapshot leaked loopback address: %+v", entry)
		}
	}
	for _, r := range state.Routes {
		if r.InterfaceIndex <= 0 || (r.Family != 4 && r.Family != 6) {
			t.Fatalf("system snapshot emitted invalid route: %+v", r)
		}
		if r.Gateway.IsValid() {
			if r.Gateway.IsUnspecified() || r.Gateway.IsLoopback() || r.Gateway.IsMulticast() || r.Gateway.Is4In6() {
				t.Fatalf("system snapshot emitted invalid route gateway: %+v", r)
			}
			if r.Gateway.Is6() && r.Gateway.IsLinkLocalUnicast() && r.Gateway.Zone() == "" {
				t.Fatalf("system snapshot emitted unzoned link-local IPv6 gateway: %+v", r)
			}
		}
	}
	observer := Observer{}
	snapshot, _ := observer.Observe(state, time.Now())
	if snapshot.GenerationID() != 1 {
		t.Fatal("system snapshot")
	}
	for _, ip := range snapshot.LocalAddresses() {
		if ip.IsLoopback() {
			t.Fatalf("normalized snapshot leaked loopback address: %s", ip)
		}
	}
}

func TestInactiveSourceCannotDelayGatewayReplacement(t *testing.T) {
	now := time.Unix(1000, 0)
	a, b := address("2001:db8:1::2", 2), address("2001:db8:1::3", 2)
	pending := address("2001:db8:9::2", 2)
	pending.Tentative = true
	initial := Route{InterfaceIndex: 2, Family: 6, Gateway: netip.MustParseAddr("fe80::1%2")}
	replacement := initial
	replacement.Gateway = netip.MustParseAddr("fe80::2%2")
	for _, tc := range []struct {
		name string
		bits uint8
	}{
		{"default", 0},
		{"complementary halves", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selector := Route{Source: netip.MustParsePrefix("2001:db8:9::/64"), InterfaceIndex: 2, Family: 6,
				Gateway: netip.MustParseAddr("fe80::9%2"), destinationBits: tc.bits}
			state := State{Addresses: []Address{a, b, pending}, Routes: []Route{initial}}
			observer := Observer{Debounce: DefaultDebounce}
			first, _ := observer.Observe(state, now)
			// An unrelated rule appearing mid-transition must not restart
			// the debounce window for a real gateway change.
			state.Routes = []Route{replacement}
			observer.Observe(state, now)
			state.Routes = append(state.Routes, selector)
			next, changed := observer.Observe(state, now.Add(DefaultDebounce))
			if !changed || next.EgressGenerationID() == first.EgressGenerationID() ||
				!slices.Equal(next.Routes(), []Route{replacement}) {
				t.Fatalf("inactive source disturbed gateway replacement: %v", next.Routes())
			}
			state.Addresses[2].Tentative = false
			observer.Observe(state, now.Add(DefaultDebounce))
			ready, changed := observer.Observe(state, now.Add(2*DefaultDebounce))
			if !changed || !slices.ContainsFunc(ready.Routes(), func(r Route) bool {
				return r.Gateway == selector.Gateway && r.AppliesTo(2, pending.IP) && !r.AppliesTo(2, a.IP)
			}) {
				t.Fatalf("newly usable source lost its own gateway: %v", ready.Routes())
			}
		})
	}
}

func TestScopedDefaultsExpireWithSourceAndIgnoreDumpOrder(t *testing.T) {
	now := time.Unix(1000, 0)
	a, b := address("2001:db8::2", 3), address("2001:db8::3", 3)
	a.PreferredUntil = now.Add(time.Minute)
	state := State{
		Addresses: []Address{a, b},
		Routes: []Route{
			{InterfaceIndex: 3, Family: 6, Origin: RoutePolicyUDP, Source: netip.PrefixFrom(a.IP, a.IP.BitLen())},
			{InterfaceIndex: 3, Family: 6, Origin: RoutePolicyUDP, Source: netip.PrefixFrom(b.IP, b.IP.BitLen())},
		},
	}
	observer := Observer{}
	observer.Observe(state, now)
	slices.Reverse(state.Routes)
	if _, changed := observer.Observe(state, now); changed {
		t.Fatal("route dump order changed generation")
	}
	snap, changed := observer.Observe(state, now.Add(time.Minute))
	if !changed || !slices.Equal(snap.LocalAddresses(), []netip.Addr{b.IP}) || len(snap.Routes()) != 1 || snap.Routes()[0].Source.Addr() != b.IP {
		t.Fatalf("expired source retained: %+v", snap)
	}
}

func TestPolicyEvidencePreservesMostSpecificMainDefaults(t *testing.T) {
	a, b, c := address("2001:db8:1::2", 7), address("2001:db8:1::3", 7), address("2001:db8:2::2", 7)
	host := netip.PrefixFrom(a.IP, a.IP.BitLen())
	subnet := netip.MustParsePrefix("2001:db8:1::/64")
	routes := []Route{
		{InterfaceIndex: 7, Family: 6, Source: host, Metric: 1},
		{InterfaceIndex: 7, Family: 6, Source: subnet, Metric: 20},
		{InterfaceIndex: 7, Family: 6, Metric: 10},
		{InterfaceIndex: 7, Family: 6, Source: host, Origin: RoutePolicyUDP, Metric: 40},
		{InterfaceIndex: 7, Family: 6, Source: subnet, Metric: 30},
	}
	observer := Observer{}
	state := State{Addresses: []Address{a, b, c}, Routes: routes}
	now := time.Unix(1000, 0)
	snap, _ := observer.Observe(state, now)
	for _, tc := range []struct {
		ip      netip.Addr
		metrics []uint32
	}{{a.IP, []uint32{1, 40}}, {b.IP, []uint32{20, 30}}, {c.IP, []uint32{10}}} {
		var got []uint32
		for _, r := range snap.Routes() {
			if r.AppliesTo(7, tc.ip) {
				got = append(got, r.Metric)
			}
		}
		if !slices.Equal(got, tc.metrics) {
			t.Fatalf("%v routes %v, want %v", tc.ip, got, tc.metrics)
		}
	}
	slices.Reverse(routes)
	if _, changed := observer.Observe(state, now); changed {
		t.Fatal("dump order changed route ownership")
	}
}
