package networkstate_test

import (
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability/gateway"
)

func TestWindowsProxyRedirectKeepsAdmittedWiFi(t *testing.T) {
	off, _, on, adjusted := networkstate.WindowsTunnelTransitions(netip.MustParseAddr("198.18.0.1"))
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

func TestWindowsRedirectWhileBothInterfacesAreBound(t *testing.T) {
	lan, vpn := netip.MustParseAddr("192.168.1.2"), netip.MustParseAddr("10.8.0.2")
	off, partial, on, _ := networkstate.WindowsTunnelTransitions(vpn)
	for _, tc := range []struct {
		name          string
		before, after networkstate.State
		selected      netip.Addr
	}{
		{"enable tunnel", off, on, lan},
		{"disable tunnel", on, off, lan},
		{"one half", off, partial, lan},
		{"selected tunnel changed", on, off, vpn},
		{"no pair evidence", off, on, netip.Addr{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectFixture(t, tc.before)
			claim := f.lease.ActiveClaim()
			udp, tcp := f.lease.PrimaryEndpoints()
			if len(udp) != 2 || len(tcp) != 2 || udp[0].Addr() != lan || udp[1].Addr() != vpn {
				t.Fatalf("expected both adapters, got UDP %v TCP %v", udp, tcp)
			}
			for _, local := range udp {
				if local.Addr() == tc.selected {
					f.observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
						LocalAddress: local.Addr().String(), LocalPort: local.Port(), Protocol: "udp",
					}})
				}
			}
			before := f.monitor.Current()
			after := f.settle(t, tc.after)
			if before.EgressGenerationID() == after.EgressGenerationID() {
				t.Fatal("new traffic missed the redirect")
			}
			if tc.selected != lan {
				if !f.lease.Retired() {
					t.Fatal("kept an allocation without a confirmed surviving pair")
				}
				select {
				case c := <-f.changes:
					if !c.ReplacesNetwork() {
						t.Fatal(c)
					}
				default:
					t.Fatal("lost recovery notification")
				}
				return
			}
			keptUDP, keptTCP := f.lease.PrimaryEndpoints()
			if f.lease.ActiveClaim() != claim || !slices.Equal(keptUDP, udp[:1]) || !slices.Equal(keptTCP, tcp[:1]) {
				t.Fatalf("only Wi-Fi should survive, got UDP %v TCP %v", keptUDP, keptTCP)
			}
			select {
			case c := <-f.changes:
				t.Fatalf("unrelated redirect triggered recovery: %+v", c)
			default:
			}
		})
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
