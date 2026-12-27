package networkstate

import (
	"net/netip"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestEgressUsesDefaultsForTheSpecificIPv6Source(t *testing.T) {
	now := time.Unix(1000, 0)
	routed := address("2001:db8::1", 1)
	extra := address("2001:db8::2", 1)
	rotated := address("2001:db8::3", 1)
	for _, origin := range []RouteOrigin{RouteMain, RoutePolicyUDP, RoutePolicyTCP} {
		state := State{
			Addresses: []Address{routed, extra},
			Routes: []Route{
				{Family: 6, InterfaceIndex: 1, Origin: origin, Source: netip.PrefixFrom(routed.IP, routed.IP.BitLen())},
				{Family: 6, InterfaceIndex: 2},
			},
		}
		var observer Observer
		first, _ := observer.Observe(state, now)
		state.Addresses[1] = rotated
		next, changed := observer.Observe(state, now)
		if !changed || next.EgressGenerationID() != first.EgressGenerationID() ||
			!slices.Contains(first.LocalAddresses(), extra.IP) || !slices.Contains(next.LocalAddresses(), rotated.IP) {
			t.Fatalf("origin %d: unrelated default made rotation affect egress: %+v", origin, next)
		}
		state.Addresses[0].Deprecated = true
		last, _ := observer.Observe(state, now)
		if last.EgressGenerationID() != last.GenerationID() || last.EgressGenerationID() == next.EgressGenerationID() {
			t.Fatalf("origin %d: lost routed source did not change egress: %+v", origin, last)
		}
	}
}

func TestEgressTracksDefaultOrderAndTiesIndependentlyOfMetricValues(t *testing.T) {
	var observer Observer
	observe := func(first, second uint32) Snapshot {
		state := State{
			Addresses: []Address{address("192.168.1.2", 2), address("10.8.0.2", 3)},
			Routes: []Route{
				{InterfaceIndex: 2, Family: 4, Metric: first},
				{InterfaceIndex: 3, Family: 4, Metric: second},
			},
		}
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	base, adjusted := observe(10, 20), observe(30, 40)
	if base.GenerationID() == adjusted.GenerationID() || !base.State().SameNetwork(adjusted.State()) ||
		base.EgressGenerationID() != adjusted.EgressGenerationID() {
		t.Fatal("metric values changed but the same exit still wins")
	}
	tied, untied, reversed := observe(30, 30), observe(30, 40), observe(40, 30)
	for _, snap := range []Snapshot{tied, untied, reversed} {
		if snap.GenerationID() != snap.EgressGenerationID() {
			t.Fatalf("lost a change to preferred exits: %+v", snap.Routes())
		}
	}
}

func TestObserverSettlesNetworkThroughRoutePreferenceChanges(t *testing.T) {
	a, b := netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("192.168.1.254")
	sample := func(gateway netip.Addr, cost uint32) State {
		return State{
			Addresses: []Address{
				address("192.168.1.2", 1), address("2001:db8:1::2", 1),
				{IP: netip.MustParseAddr("2001:db8:2::2"), InterfaceIndex: 2, Class: ClassVPN},
				{IP: netip.MustParseAddr("2001:db8:3::2"), InterfaceIndex: 3, Class: ClassVPN},
			},
			Routes: []Route{
				{Family: 4, InterfaceIndex: 1, Gateway: gateway},
				{Family: 6, InterfaceIndex: 1, Metric: 10},
				{Family: 6, InterfaceIndex: 2, Metric: cost},
				{Family: 6, InterfaceIndex: 3, Metric: 30},
			},
		}
	}
	for _, tc := range []struct {
		name                string
		first, middle, last State
		settled, egress     bool
	}{
		{"backup order oscillates", sample(b, 20), sample(b, 40), sample(b, 21), true, true},
		{"latest order wins", sample(b, 20), sample(b, 20), sample(b, 40), true, true},
		{"cost only", sample(b, 20), sample(b, 21), sample(b, 22), true, true},
		{"ranking alone must settle", sample(a, 20), sample(a, 40), sample(a, 20), false, false},
		{"gateway cannot inherit ranking time", sample(a, 20), sample(b, 20), sample(b, 40), false, true},
		{"gateway reverted", sample(b, 20), sample(a, 25), sample(b, 20), false, true},
		{"new IPv6 winner", sample(b, 20), sample(b, 5), sample(b, 5), false, true},
		{"new IPv6 tie", sample(b, 20), sample(b, 10), sample(b, 10), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Unix(1000, 0)
			observer := Observer{Debounce: DefaultDebounce}
			base, _ := observer.Observe(sample(a, 25), now)
			for i, state := range []State{tc.first, tc.middle} {
				if _, changed := observer.Observe(state, now.Add(time.Duration(i)*DefaultDebounce/2)); changed {
					t.Fatal("published a transient sample")
				}
			}
			snap, changed := observer.Observe(tc.last, now.Add(DefaultDebounce))
			if changed != tc.settled {
				t.Fatalf("changed at original deadline = %v, want %v", changed, tc.settled)
			}
			if !changed {
				snap, changed = observer.Observe(tc.last, now.Add(2*DefaultDebounce))
			}
			if !changed || !snap.State().Equivalent(normalize(tc.last, now)) ||
				(snap.EgressGenerationID() != base.EgressGenerationID()) != tc.egress {
				t.Fatalf("wrong settled observation: %+v", snap)
			}
		})
	}
}

func TestDefaultNeedsApplicableSourceToAffectEgress(t *testing.T) {
	var observer Observer
	state := State{Addresses: []Address{address("192.168.1.2", 2), address("fe80::2%2", 2)}}
	observe := func() Snapshot {
		snap, _ := observer.Observe(state, time.Now())
		return snap
	}
	before := observe()
	state.Routes = []Route{{Family: 6, InterfaceIndex: 2, Gateway: netip.MustParseAddr("fe80::1%2")}}
	unused := observe()
	if unused.GenerationID() == before.GenerationID() || unused.EgressGenerationID() != before.EgressGenerationID() ||
		!before.State().SameBindings(unused.State()) {
		t.Fatal("a discovery address made an IPv6 default an active dependency")
	}
	state.Addresses = append(state.Addresses, address("2001:db8::2", 2))
	active := observe()
	state.Routes[0].Gateway = netip.MustParseAddr("fe80::3%2")
	replaced := observe()
	if active.EgressGenerationID() == unused.EgressGenerationID() || replaced.EgressGenerationID() == active.EgressGenerationID() ||
		active.State().SameBindings(replaced.State()) {
		t.Fatal("a usable IPv6 source must track the gateway it acquired")
	}
}

func TestEgressSubscriptionSkipsOnlyUnroutedGlobalIPv6(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		source := &fakeSource{state: State{Addresses: []Address{address("2001:db8::1", 1)}}}
		watcher := NewWatcher(WatcherConfig{Source: source, Interval: time.Hour})
		defer watcher.Close()
		host, unsubscribe := watcher.Subscribe()
		defer unsubscribe()
		var wakes int
		go watcher.WatchEgress(t.Context(), func() { wakes++ })
		synctest.Wait()
		if snapshot := watcher.Current(); snapshot.EgressGenerationID() != 1 || wakes != 0 {
			t.Fatalf("unexpected baseline: %+v, wakes=%d", snapshot, wakes)
		}

		settle := func(wantWakes int) {
			t.Helper()
			for range 2 {
				time.Sleep(DefaultPollInterval)
				if _, _, err := watcher.Step(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Wait()
			select {
			case <-host:
			default:
				t.Fatal("host missed settled change")
			}
			if wakes != wantWakes {
				t.Fatalf("snapshot %+v: wakes=%d, want %d", watcher.Current(), wakes, wantWakes)
			}
		}
		source.state.Addresses[0] = address("2001:db8::2", 1)
		settle(0)
		source.state.Addresses = append(source.state.Addresses, address("fd00::1", 1))
		settle(1)
		source.state.ResumeSequence++
		settle(2)
		source.state.Routes = []Route{{InterfaceIndex: 1, Family: 6}}
		settle(3)
		source.state.Addresses[0] = address("2001:db8::3", 1)
		settle(4)
		source.state.Routes[0].Gateway = netip.MustParseAddr("fe80::1")
		settle(5)
	})
}
