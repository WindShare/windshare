package networkstate_test

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
)

func TestWindowsProxyRedirectKeepsAdmittedWiFi(t *testing.T) {
	off, on, adjusted := networkstate.WindowsProxyTransitions()
	f := newDirectFixture(t, off)
	claim := f.lease.ActiveClaim()
	if got := f.lease.PrimaryAddresses(); claim == nil || !slices.Equal(got, []netip.Addr{netip.MustParseAddr("192.168.1.2")}) {
		t.Fatalf("expected a Wi-Fi-only provider, got %v", got)
	}
	for _, tc := range []struct {
		state    networkstate.State
		redirect bool
	}{{on, true}, {adjusted, false}, {off, true}} {
		before := f.monitor.Current()
		after := f.settle(t, tc.state)
		if before.GenerationID() == after.GenerationID() ||
			(before.EgressGenerationID() != after.EgressGenerationID()) != tc.redirect {
			t.Fatalf("incorrect egress transition %d -> %d", before.EgressGenerationID(), after.EgressGenerationID())
		}
		if f.lease.Retired() || f.lease.ActiveClaim() != claim {
			t.Fatal("a proxy change revoked an unrelated Wi-Fi provider")
		}
		select {
		case change := <-f.changes:
			t.Fatalf("unexpected direct recovery: %+v", change)
		default:
		}
	}
}

func TestWindowsShadowedGatewayDoesNotAuthorizeMapping(t *testing.T) {
	withDefault, withoutDefault := networkstate.WindowsShadowedGateway()
	var observer networkstate.Observer
	snap, _ := observer.Observe(withDefault, time.Now())
	if _, changed := observer.Observe(withoutDefault, time.Now()); changed {
		t.Fatal("removing a fully covered default triggered a network change")
	}
	var routers []netip.Addr
	for _, client := range gateway.Defaults(snap, nil) {
		if pcp, ok := client.(*gateway.PCP); ok {
			routers = append(routers, pcp.Server.Addr())
		}
	}
	if !slices.Equal(routers, []netip.Addr{netip.MustParseAddr("10.8.0.1")}) {
		t.Fatalf("unexpected PCP routers: %v", routers)
	}
}
