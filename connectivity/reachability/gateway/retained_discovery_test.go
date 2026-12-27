package gateway

import (
	"context"
	"encoding/binary"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

type retainedDiscovery struct {
	t         *testing.T
	observer  networkstate.Observer
	discovery *Discovery
	authority *r.Authority
	snapshot  networkstate.Snapshot
	exchange  Exchange
}

const retainedLeaseTTL = 20 * time.Second

func newRetainedDiscovery(t *testing.T, acquire func(context.Context, networkstate.Address) (DHCPOptions, error), exchange Exchange) *retainedDiscovery {
	t.Helper()
	f := &retainedDiscovery{
		t: t, discovery: NewDiscovery(fakeDHCPSource{acquire: acquire}),
		authority: r.New(r.Config{LeaseTTL: retainedLeaseTTL}), exchange: exchange,
	}
	t.Cleanup(f.discovery.Close)
	t.Cleanup(func() { f.authority.Close(context.Background()) })
	return f
}

// An unrelated IPv6 exit changes the shared catalog while the IPv4 socket
// and its outstanding content demand remain valid.
func (f *retainedDiscovery) publish(others ...r.Gateway) {
	if f.snapshot.GenerationID() == 0 {
		f.snapshot = discoverySnapshot(&f.observer, 0)
	} else {
		state := f.snapshot.State()
		if len(state.Routes) == 1 {
			state.Addresses = append(state.Addresses, networkstate.Address{InterfaceIndex: 8, IP: netip.MustParseAddr("2001:db8::2")})
			state.Routes = append(state.Routes, networkstate.Route{Family: 6, InterfaceIndex: 8})
		} else {
			state.Addresses = state.Addresses[:1]
			state.Routes = state.Routes[:1]
		}
		f.snapshot, _ = f.observer.Observe(state, time.Now())
	}
	gateways := f.discovery.Gateways(f.snapshot, nil)
	p := gateways[0].(*discoveredPCP)
	p.fallback.Exchange = f.exchange
	plan := append([]r.Gateway{p}, others...)
	if len(f.snapshot.Routes()) > 1 {
		// The newly added interface can precede the retained one in the catalog.
		plan = append([]r.Gateway{&PCP{Egress: "8", Server: netip.MustParseAddrPort("[2001:db8::1]:5351")}}, plan...)
	}
	f.authority.SetGateways(f.snapshot.GenerationID(), plan)
}

func (f *retainedDiscovery) admit(id string, endpoint r.Endpoint) {
	f.t.Helper()
	d := r.Demand{ID: id, Endpoint: endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}
	if err := f.authority.SetDemand(d); err != nil {
		f.t.Fatal(err)
	}
	f.reconcile()
}

func (f *retainedDiscovery) reconcile() {
	f.authority.Reconcile(f.t.Context(), nil)
	synctest.Wait()
}

func (f *retainedDiscovery) refresh() {
	f.t.Helper()
	select {
	case changes := <-f.discovery.Changes():
		f.authority.RefreshUnavailable(changes)
	default:
		f.t.Fatal("active demand did not discover the new PCP server")
	}
	f.reconcile()
}

func provisionedDHCP(context.Context, networkstate.Address) (DHCPOptions, error) {
	return DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, nil
}

func (f *retainedDiscovery) warmCatalog() {
	f.t.Helper()
	// Another listener on the same interface may have finished discovery.
	p := f.discovery.Gateways(f.snapshot, nil)[0].(*discoveredPCP)
	p.DiscoverRouters(r.DefaultRouterFallback)
	synctest.Wait()
}

func TestRetainedDemandAcceptsProvisionedDefaultRouter(t *testing.T) {
	for _, tc := range []struct {
		name string
		warm bool
	}{
		{"discovery completes after refresh", false},
		{"discovery completes before refresh", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var lookups int
				var probes []netip.AddrPort
				f := newRetainedDiscovery(t, func(ctx context.Context, address networkstate.Address) (DHCPOptions, error) {
					lookups++
					if lookups == 1 {
						return provisionedDHCP(ctx, address)
					}
					return DHCPOptions{V4: []byte{4, 192, 168, 1, 1}}, nil
				}, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
					probes = append(probes, dst)
					if dst == provisionedServer(1) {
						return pcpResponse(body), nil
					}
					return nil, r.ErrUnavailable
				})
				f.publish()
				f.warmCatalog()
				f.refresh()
				f.admit("download", request().Endpoint)
				time.Sleep(r.DefaultHeadStart)
				f.reconcile()
				f.publish()
				if tc.warm {
					f.warmCatalog()
				}
				f.reconcile()
				if !tc.warm {
					if !slices.Equal(probes, []netip.AddrPort{provisionedServer(9)}) {
						t.Fatal("cold cache authorized a speculative write", probes)
					}
					f.refresh()
				}
				want := []netip.AddrPort{provisionedServer(9), provisionedServer(1)}
				if lookups != 2 || !slices.Equal(probes, want) || len(f.authority.Facts()) != 1 {
					t.Fatal("missed the newly provisioned router", lookups, probes, f.authority.Facts())
				}
			})
		})
	}
}

func TestRetainedDemandDoesNotReplayReturningServers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// The cold first lookup uses .1 before DHCP supplies .9. Later
		// catalogs can explicitly name either server again in any order.
		servers := []byte{9, 1, 10, 9, 1}
		var lookups int
		var probes []netip.AddrPort
		f := newRetainedDiscovery(t, func(context.Context, networkstate.Address) (DHCPOptions, error) {
			host := servers[lookups]
			lookups++
			return DHCPOptions{V4: []byte{4, 192, 168, 1, host}}, nil
		}, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, _ []byte) ([]byte, error) {
			probes = append(probes, dst)
			return nil, r.ErrUnavailable
		})
		f.publish()
		f.admit("download", request().Endpoint)
		time.Sleep(r.DefaultHeadStart)
		f.reconcile()
		f.refresh()
		for range servers[1:] {
			f.publish()
			f.reconcile()
			f.refresh()
		}
		want := []netip.AddrPort{provisionedServer(1), provisionedServer(9), provisionedServer(10)}
		if lookups != len(servers) || !slices.Equal(probes, want) {
			t.Fatal("catalog replacement renewed a spent probe", lookups, probes)
		}
	})
}

func TestRetainedDemandResumesDiscoveryWithoutReplayingFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups, natCalls int
		var servers []netip.AddrPort
		f := newRetainedDiscovery(t, func(ctx context.Context, address networkstate.Address) (DHCPOptions, error) {
			lookups++
			if lookups == 1 {
				return DHCPOptions{}, r.ErrUnavailable
			}
			if lookups == 4 {
				return DHCPOptions{V4: []byte{4, 192, 168, 1, 9, 4, 192, 168, 1, 10}}, nil
			}
			return provisionedDHCP(ctx, address)
		}, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, _ []byte) ([]byte, error) {
			servers = append(servers, dst)
			return nil, r.ErrUnavailable
		})
		nat := &NATPMP{Server: provisionedServer(1), Egress: request().Endpoint.Egress,
			Exchange: func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
				natCalls++
				return nil, r.ErrUnavailable
			}}
		f.publish(nat)
		f.admit("download", request().Endpoint)
		time.Sleep(r.DefaultHeadStart)
		f.reconcile()
		for range 3 {
			f.publish(nat)
			f.reconcile()
			f.refresh()
			f.reconcile()
		}
		want := []netip.AddrPort{provisionedServer(1), provisionedServer(9), provisionedServer(10)}
		if lookups != 4 || natCalls != 1 || !slices.Equal(servers, want) {
			t.Fatal("expected only the new server to reopen creation", lookups, natCalls, servers)
		}
	})
}

func TestRetainedLeaseKeepsOriginalOwnerThroughCatalogReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var f *retainedDiscovery
		var operations []string
		var lookups int
		f = newRetainedDiscovery(t, func(ctx context.Context, address networkstate.Address) (DHCPOptions, error) {
			lookups++
			return provisionedDHCP(ctx, address)
		}, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst != provisionedServer(1) {
				t.Error("lease operation redirected to", dst)
			}
			switch {
			case binary.BigEndian.Uint32(body[4:8]) == 0:
				operations = append(operations, "delete")
			case binary.BigEndian.Uint16(body[42:44]) != 0:
				operations = append(operations, "renew")
			default:
				operations = append(operations, "create")
				// The grant arrives after the catalog that admitted the write is gone.
				f.exchange = func(context.Context, netip.Addr, netip.AddrPort, []byte) ([]byte, error) {
					t.Error("a new discovery client took over a live lease")
					return nil, r.ErrUnavailable
				}
				f.publish()
			}
			return pcpResponse(body), nil
		})
		f.publish()
		f.admit("download", request().Endpoint)
		time.Sleep(r.DefaultHeadStart)
		f.reconcile()
		f.publish()
		time.Sleep(retainedLeaseTTL / 2)
		f.reconcile()
		if len(f.authority.Facts()) != 1 || lookups > 1 {
			t.Fatal("catalog churn displaced an active lease", f.authority.Facts(), lookups)
		}
		f.authority.Withdraw("download")
		time.Sleep(r.DefaultGrace)
		f.reconcile()
		if !slices.Equal(operations, []string{"create", "renew", "delete"}) {
			t.Fatal("lost original lease lifecycle", operations)
		}
	})
}

func TestRetainedLeaseLossReopensCurrentDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRetainedDiscovery(t, provisionedDHCP, func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
			reply := pcpResponse(body)
			if binary.BigEndian.Uint16(body[42:44]) != 0 {
				// The original responder explicitly withdraws the grant at renewal.
				clear(reply[4:8])
			}
			return reply, nil
		})
		f.publish()
		f.admit("download", request().Endpoint)
		time.Sleep(r.DefaultHeadStart)
		f.reconcile()
		if facts := f.authority.Facts(); len(facts) != 1 || facts[0].GatewayID != provisionedServer(1).String() {
			t.Fatal("missing initial grant", facts)
		}
		f.exchange = func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			if dst == provisionedServer(9) {
				return pcpResponse(body), nil
			}
			return nil, r.ErrUnavailable
		}
		f.publish()
		time.Sleep(retainedLeaseTTL / 2)
		f.reconcile()
		f.reconcile()
		f.refresh()
		if facts := f.authority.Facts(); len(facts) != 1 || facts[0].GatewayID != provisionedServer(9).String() {
			t.Fatal("replacement mapping missed the current catalog", facts)
		}
	})
}

func TestRetainedDemandDiscoversWithoutAnotherListener(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var servers []netip.AddrPort
		f := newRetainedDiscovery(t, provisionedDHCP, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			servers = append(servers, dst)
			if dst == provisionedServer(9) {
				return pcpResponse(body), nil
			}
			return nil, r.ErrUnavailable
		})
		f.publish()
		f.admit("old", request().Endpoint)
		time.Sleep(r.DefaultHeadStart / 2)
		f.publish()
		f.reconcile()
		if len(servers) != 0 {
			t.Fatal("catalog replacement skipped head start")
		}
		time.Sleep(r.DefaultHeadStart / 2)
		f.reconcile()
		f.refresh()
		if !slices.Equal(servers, []netip.AddrPort{provisionedServer(1), provisionedServer(9)}) || len(f.authority.Facts()) != 1 {
			t.Fatal("retained demand missed the DHCP server", servers)
		}
	})
}

func TestRetainedAndNewListenersShareCurrentDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lookups int
		var mu sync.Mutex
		attempts := make(map[uint16][]netip.AddrPort)
		f := newRetainedDiscovery(t, func(ctx context.Context, address networkstate.Address) (DHCPOptions, error) {
			lookups++
			return provisionedDHCP(ctx, address)
		}, func(_ context.Context, _ netip.Addr, dst netip.AddrPort, body []byte) ([]byte, error) {
			port := binary.BigEndian.Uint16(body[40:42])
			mu.Lock()
			attempts[port] = append(attempts[port], dst)
			mu.Unlock()
			if dst == provisionedServer(9) {
				return pcpResponse(body), nil
			}
			return nil, r.ErrUnavailable
		})
		f.publish()
		old := request().Endpoint
		f.admit("old", old)
		f.publish()
		fresh := old
		fresh.Generation = f.snapshot.GenerationID()
		fresh.Local = netip.AddrPortFrom(old.Local.Addr(), old.Local.Port()+1)
		f.admit("new", fresh)
		time.Sleep(r.DefaultHeadStart)
		f.reconcile()
		f.refresh()
		if lookups != 1 || len(f.authority.Facts()) != 2 {
			t.Fatal("listeners did not share discovery", lookups, attempts)
		}
		for _, ep := range []r.Endpoint{old, fresh} {
			got := attempts[ep.Local.Port()]
			if len(got) == 0 || got[len(got)-1] != provisionedServer(9) || len(got) > 2 {
				t.Fatal("wrong server or replayed probe", ep, got)
			}
		}
	})
}
