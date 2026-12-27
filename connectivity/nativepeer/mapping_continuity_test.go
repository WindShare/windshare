package nativepeer

import (
	"net/netip"
	"testing"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	"github.com/windshare/windshare/connectivity/pionpeer"
	"github.com/windshare/windshare/connectivity/reachability"
)

// The forwarding router and the two port grants can all be independent.
// Both gateways use the same opaque diagnostic ID.
type grantRouter struct {
	mappedGateway
	addr     netip.Addr
	protocol reachability.Protocol
}

func (g *grantRouter) CreationRouter() netip.Addr { return g.addr }
func (g *grantRouter) Applicable(req reachability.Request) bool {
	return req.Endpoint.Protocol == g.protocol
}

func TestSelectedMappingRequiresItsGrantAndForwardingPath(t *testing.T) {
	for _, tc := range []struct {
		name                                                 string
		beforeRemoval                                        time.Duration
		backupGrantedUDP, redirect, expireDuringLookup, keep bool
	}{
		{name: "unused TCP gateway withdrawn during grace", keep: true},
		{name: "unused backup withdrawn after renewal", beforeRemoval: time.Minute / 2, keep: true},
		{name: "backup issued the selected mapping", backupGrantedUDP: true},
		{name: "forwarding moved despite surviving grant", redirect: true},
		{name: "grant expired during route lookup", expireDuringLookup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			n, state := h.native, &h.monitor.state
			defer n.Close(t.Context())
			main, backup := netip.MustParseAddr("192.0.2.254"), netip.MustParseAddr("192.0.2.252")
			state.Routes = []networkstate.Route{
				{InterfaceIndex: 1, Family: 4, Gateway: main, Metric: 10},
				{InterfaceIndex: 1, Family: 4, Gateway: backup, Metric: 30},
			}
			udp := &grantRouter{addr: main, protocol: reachability.UDP}
			tcp := &grantRouter{addr: backup, protocol: reachability.TCP}
			if tc.backupGrantedUDP {
				udp.addr, tcp.addr = tcp.addr, udp.addr
			}
			n.config.Reachability.SetGateways(1, []reachability.Gateway{udp, tcp})
			var lookups int
			n.pathLookup = func(networkstate.BoundPath) (int, netip.Addr, error) {
				lookups++
				if lookups == 2 {
					if tc.expireDuringLookup {
						h.now = h.now.Add(time.Minute)
					}
					if tc.redirect {
						return 1, netip.MustParseAddr("192.0.2.253"), nil
					}
				}
				return 1, main, nil
			}
			req := request(1)
			changes, err := n.SetDemand(req.ProtocolSessionID, req.Binding.PeerPathID, true)
			if err != nil {
				t.Fatal(err)
			}
			h.startProvider(t, req)
			n.Maintain(t.Context())
			h.now = h.now.Add(reachability.DefaultHeadStart)
			n.Maintain(t.Context())
			cfg := h.requests[0]
			if len(cfg.CurrentMappings()) != 2 {
				t.Fatal("missing independent TCP and UDP grants")
			}
			cfg.Observe(pionpeer.Event{Pair: &pionpeer.PairFacts{
				LocalType: "srflx", LocalAddress: "8.8.8.8", LocalPort: 4242, Protocol: "udp",
				LocalBase: cfg.SocketLease.Endpoints()[0], RemoteAddress: "203.0.113.3", RemotePort: 5678,
			}})
			n.SetAdmitted(req.ProtocolSessionID, req.Binding, true)
			claim := cfg.SocketLease.ActiveClaim()
			if tc.beforeRemoval != 0 {
				h.now = h.now.Add(tc.beforeRemoval)
				n.Maintain(t.Context())
			}
			select {
			case <-changes:
			default:
			}
			state.Routes = state.Routes[:1]
			n.Maintain(t.Context())
			var recovery bool
			select {
			case change := <-changes:
				recovery = change.ReplacesNetwork()
			default:
			}
			if claim == nil || cfg.SocketLease.Retired() == tc.keep || recovery == tc.keep {
				t.Fatalf("retired=%v recovery=%v want retained=%v", cfg.SocketLease.Retired(), recovery, tc.keep)
			}
			if !tc.keep {
				return
			}
			facts := n.config.Reachability.Facts()
			if cfg.SocketLease.ActiveClaim() != claim || len(facts) != 1 || facts[0].Endpoint.Protocol != reachability.UDP ||
				udp.deletes.Load() != 0 || tcp.deletes.Load() != 1 || lookups != 2 {
				t.Fatalf("claim or lease lost: facts=%v deletes=%d/%d lookups=%d", facts, udp.deletes.Load(), tcp.deletes.Load(), lookups)
			}
			h.now = h.now.Add(time.Minute / 2)
			n.Maintain(t.Context())
			if next := n.config.Reachability.Facts(); len(next) != 1 || !next[0].ExpiresAt.After(facts[0].ExpiresAt) {
				t.Fatal("retained mapping stopped renewing")
			}
		})
	}
}
