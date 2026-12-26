package nativepeer

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/windshare/windshare/connectivity/networkstate"
)

func TestUnselectedIPv6RotationKeepsAdmittedProviderAndLease(t *testing.T) {
	_, clock, makeNative := newAdmissionFixture(t, 0)
	n := makeNative()
	spare := netip.MustParseAddr("2001:db8::1")
	rotated := netip.MustParseAddr("2001:db8::3")
	source := &countingNetworkSource{state: networkstate.State{
		Addresses: []networkstate.Address{
			{InterfaceIndex: 1, IP: netip.MustParseAddr("192.0.2.1")},
			{InterfaceIndex: 1, IP: spare},
			{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")},
		},
		Routes: []networkstate.Route{{InterfaceIndex: 1, Family: 4, Gateway: netip.MustParseAddr("192.0.2.254")}},
	}}
	watcher := networkstate.NewWatcher(networkstate.WatcherConfig{Source: source, Now: clock.Now})
	defer watcher.Close()
	n.config.Monitor = watcher
	req := request(1)
	prepared, err := n.PrepareAttempt(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := prepared.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
	changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
	if err != nil {
		t.Fatal(err)
	}
	lease := prepared.path.lease
	if lease.HostOnly() != spare {
		t.Fatal("missing standby socket")
	}
	settle := func() {
		// Advance both samples through the real debounce without waiting on a ticker.
		for range 2 {
			clock.advance(networkstate.DefaultPollInterval)
			n.Maintain(t.Context())
		}
	}
	source.state.Addresses[2].IP = rotated
	settle()
	if seen := watcher.Current(); seen.GenerationID() != 2 || !slices.Contains(seen.LocalAddresses(), rotated) {
		t.Fatalf("rotation missing from host observations: %v", seen.LocalAddresses())
	}
	if n.NetworkGeneration() != 1 || prepared.ctx.Err() != nil {
		t.Fatalf("unrelated rotation replaced direct generation: %d, %v", n.NetworkGeneration(), prepared.ctx.Err())
	}
	select {
	case change := <-changes:
		t.Fatalf("spurious peer restart: %+v", change)
	default:
	}
	retained, err := lease.Retain()
	if err != nil {
		t.Fatal(err)
	}
	_ = retained.Close()
	retry, err := n.PrepareAttempt(t.Context(), request(2))
	if err != nil {
		t.Fatal(err)
	}
	if retry.generation != lease.GenerationID() || retry.path.lease != lease {
		t.Error("retry left the live socket generation")
	}
	retry.Close()

	source.state.Addresses[1].Deprecated = true
	settle()
	select {
	case change := <-changes:
		if !change.LocalNetworkChanged || change.NetworkGenerationID != watcher.Current().GenerationID() || prepared.ctx.Err() == nil {
			t.Fatalf("replacement did not retire old provider: %+v", change)
		}
	default:
		t.Fatal("lost selected standby change")
	}
}

func TestDelayedObservationCannotUndoNewerUnselectedRotation(t *testing.T) {
	h := newHarness(t)
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::1")})
	h.native.Maintain(t.Context())
	h.monitor.state.Addresses[0].IP = netip.MustParseAddr("192.0.2.2")
	stale, _, _ := h.monitor.Poll(t.Context(), h.now)
	h.monitor.state.Addresses[0].IP = netip.MustParseAddr("192.0.2.1")
	h.monitor.state.Addresses = append(h.monitor.state.Addresses, networkstate.Address{InterfaceIndex: 1, IP: netip.MustParseAddr("2001:db8::2")})
	h.native.Maintain(t.Context())
	if h.native.applySnapshot(stale) || h.native.NetworkGeneration() != 1 {
		t.Fatal("out-of-order poll superseded the last observation")
	}
}
