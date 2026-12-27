package gateway

import (
	"context"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/windshare/windshare/connectivity/networkstate"
	r "github.com/windshare/windshare/connectivity/reachability"
)

type fakeDHCPSource struct {
	acquire func(context.Context, networkstate.Address) (DHCPOptions, error)
}

func (s fakeDHCPSource) Acquire(ctx context.Context, address networkstate.Address) (DHCPOptions, error) {
	return s.acquire(ctx, address)
}
func discoverySnapshot(observer *networkstate.Observer, resume uint64) networkstate.Snapshot {
	snapshot, _ := observer.Observe(networkstate.State{ResumeSequence: resume, Addresses: []networkstate.Address{{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7, AdapterID: "adapter"}}, Routes: []networkstate.Route{{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")}}}, time.Now())
	return snapshot
}
func TestDiscoveryAsyncCacheAndMappedAuthority(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	option := []byte{4, 192, 168, 1, 9}
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		once.Do(func() { close(started) })
		<-release
		return DHCPOptions{V4: option}, nil
	}})
	defer discovery.Close()
	observer := networkstate.Observer{}
	snapshot := discoverySnapshot(&observer, 0)
	gateways := discovery.Gateways(snapshot, nil)
	client := gateways[0].(*discoveredPCP)
	var used []netip.Addr
	client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
		used = append(used, server.Addr())
		return pcpResponse(body), nil
	}
	leaseResult := client.Create(context.Background(), request())
	lease, err := leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if len(used) != 1 || used[0].String() != "192.168.1.1" {
		t.Fatal("default route blocked on DHCP")
	}
	close(release)
	select {
	case <-discovery.Changes():
	case <-time.After(time.Second):
		t.Fatal("cache completion not observed")
	}
	leaseResult = client.Create(context.Background(), request())
	lease, err = leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	if used[1].String() != "192.168.1.9" {
		t.Fatal("DHCP precedence", used)
	}
	leaseResult = client.Renew(context.Background(), request(), lease)
	lease, err = leaseResult.Lease, leaseResult.Err
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Delete(context.Background(), request(), lease); err != nil {
		t.Fatal(err)
	}
	if used[2].String() != "192.168.1.9" || used[3].String() != "192.168.1.9" {
		t.Fatal("renewal changed server")
	}
	if err = client.Renew(context.Background(), request(), r.Lease{}).Err; err == nil {
		t.Fatal("bad token")
	}
	if err = client.Delete(context.Background(), request(), r.Lease{}); err == nil {
		t.Fatal("bad token")
	}
	option[0] = 0
	if err := client.Create(t.Context(), request()).Err; err != nil || used[4].String() != "192.168.1.9" {
		t.Fatal("platform buffer mutated cached servers", used, err)
	}
}
func TestDiscoveryRetirementAndWorkerBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{}, MaxDHCPWorkers+1)
		release := make(chan struct{})
		d := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
			started <- struct{}{}
			// A synchronous platform call may ignore cancellation until it returns.
			<-release
			return DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, nil
		}})
		d.workers = make(chan struct{}, MaxDHCPWorkers)
		observer := networkstate.Observer{}
		for i := range MaxDHCPWorkers + 1 {
			p := d.Gateways(discoverySnapshot(&observer, uint64(i)), nil)[0].(*discoveredPCP)
			p.DiscoverRouters(r.DefaultRouterFallback)
			synctest.Wait()
		}
		if len(started) != MaxDHCPWorkers || len(d.workers) != MaxDHCPWorkers {
			t.Fatal("retired calls must hold capacity until the platform returns")
		}
		d.Close()
		synctest.Wait()
		close(release)
		synctest.Wait()
		if len(started) != MaxDHCPWorkers || len(d.workers) != 0 || len(d.Changes()) != 0 {
			t.Fatal("retired work ran, leaked capacity or published a change")
		}
	})
}

func TestDiscoveryQueuesOneLookupPerInterface(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		state := multiInterfaceState()
		snapshot, _ := (&networkstate.Observer{}).Observe(state, time.Now())
		release := make(chan struct{})
		calls := make(chan int, len(state.Routes)+1)
		d := NewDiscovery(fakeDHCPSource{acquire: func(_ context.Context, address networkstate.Address) (DHCPOptions, error) {
			calls <- address.InterfaceIndex
			if address.InterfaceIndex != 9 {
				<-release
				return DHCPOptions{}, r.ErrUnavailable
			}
			return DHCPOptions{V4: []byte{4, 10, 0, 9, 99}}, nil
		}})
		defer d.Close()
		d.workers = make(chan struct{}, MaxDHCPWorkers)
		var queued *discoveredPCP
		for _, gw := range d.Gateways(snapshot, nil) {
			if p, ok := gw.(*discoveredPCP); ok {
				queued = p
				p.DiscoverRouters(r.DefaultRouterFallback)
				synctest.Wait()
			}
		}
		req := request()
		req.Endpoint.Egress = queued.fallback.Egress
		req.Endpoint.Local = netip.AddrPortFrom(queued.address.IP, req.Endpoint.Local.Port())
		checkPCPServer(t, queued, req, "10.0.9.1", true)
		synctest.Wait()
		if len(calls) != MaxDHCPWorkers {
			t.Fatal("a queued lookup bypassed the process limit")
		}
		close(release)
		synctest.Wait()
		if len(calls) != len(state.Routes) || len(d.Changes()) != 1 {
			t.Fatalf("platform calls=%d changes=%d", len(calls), len(d.Changes()))
		}
		if got := <-d.Changes(); !slices.Equal(got, []r.GatewayNetwork{req.Endpoint.GatewayNetwork()}) {
			t.Fatalf("unexpected network refresh: %v", got)
		}
		checkPCPServer(t, queued, req, "10.0.9.99", false)
	})
}

func TestDiscoveryUnavailableDoesNotNotify(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
			return DHCPOptions{}, r.ErrUnavailable
		}})
		defer d.Close()
		client := d.Gateways(discoverySnapshot(&networkstate.Observer{}, 0), nil)[0].(*discoveredPCP)
		client.DiscoverRouters(r.DefaultRouterFallback)
		synctest.Wait()
		select {
		case <-d.Changes():
			t.Fatal("unavailable created catalog change")
		default:
		}
	})
	if NewDiscovery(nil) == nil {
		t.Fatal("default source")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (SystemDHCPSource{}).Acquire(ctx, networkstate.Address{}); err == nil {
		t.Fatal("unsupported/cancelled")
	}
}

func dualStackDiscoverySnapshot(observer *networkstate.Observer) networkstate.Snapshot {
	snapshot, _ := observer.Observe(networkstate.State{
		Addresses: []networkstate.Address{
			{IP: netip.MustParseAddr("192.168.1.2"), InterfaceIndex: 7, AdapterID: "adapter"},
			{IP: netip.MustParseAddr("2606:4700::1"), InterfaceIndex: 7, AdapterID: "adapter"},
		},
		Routes: []networkstate.Route{
			{InterfaceIndex: 7, Family: 4, Gateway: netip.MustParseAddr("192.168.1.1")},
			{InterfaceIndex: 7, Family: 6, Gateway: netip.MustParseAddr("fe80::1%7")},
		},
	}, time.Now())
	return snapshot
}

func multiInterfaceState() networkstate.State {
	var state networkstate.State
	for _, index := range []int{7, 8, 9} {
		ip := netip.AddrFrom4([4]byte{10, 0, byte(index), 1})
		state.Addresses = append(state.Addresses, networkstate.Address{IP: ip.Next(), InterfaceIndex: index})
		state.Routes = append(state.Routes, networkstate.Route{InterfaceIndex: index, Family: 4, Gateway: ip})
	}
	return state
}

func TestDiscoveryCoalescesOnlyChangedNetworks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		observer := networkstate.Observer{}
		state := multiInterfaceState()
		snapshot, _ := observer.Observe(state, time.Now())
		d := NewDiscovery(fakeDHCPSource{acquire: func(_ context.Context, address networkstate.Address) (DHCPOptions, error) {
			// The third interface re-advertises its existing default router.
			return DHCPOptions{V4: []byte{4, 10, 0, 9, 1}}, nil
		}})
		defer d.Close()
		for _, gw := range d.Gateways(snapshot, nil) {
			if p, ok := gw.(*discoveredPCP); ok {
				p.DiscoverRouters(r.DefaultRouterFallback)
				synctest.Wait()
			}
		}
		var want []r.GatewayNetwork
		for _, route := range state.Routes[:2] {
			want = append(want, r.NewGatewayNetwork(snapshot.GenerationID(), EgressID(route.InterfaceIndex), route.Gateway))
		}
		select {
		case got := <-d.Changes():
			if !slices.Equal(got, want) {
				t.Fatalf("networks = %v, want %v", got, want)
			}
		default:
			t.Fatal("lost discovery changes")
		}
		// A queued update must be retired even when the interface is reused.
		state.ResumeSequence++
		next, _ := observer.Observe(state, time.Now())
		client := d.Gateways(next, nil)[0].(*discoveredPCP)
		client.DiscoverRouters(r.DefaultRouterFallback)
		synctest.Wait()
		state.ResumeSequence++
		next, _ = observer.Observe(state, time.Now())
		d.Gateways(next, nil)
		select {
		case <-d.Changes():
			t.Fatal("retired catalog change survived a network switch")
		default:
		}
	})
}

func TestDiscoveryCrossFamilyDHCPFallback(t *testing.T) {
	v6 := netip.MustParseAddr("2001:4860::1").As16()
	mapped := netip.MustParseAddr("192.168.1.9").As16()
	for _, tc := range []struct {
		name           string
		options        DHCPOptions
		wantV4, wantV6 string
		failV4         bool
	}{
		{"native IPv6", DHCPOptions{V6: [][]byte{v6[:]}}, "192.168.1.1", "2001:4860::1", false},
		{"mapped IPv4", DHCPOptions{V6: [][]byte{mapped[:]}}, "192.168.1.9", "fe80::1%7", false},
		{"same-family failure", DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, "192.168.1.9", "fe80::1%7", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, clients := dualStackGateways(t, tc.options)
			v4 := clients[0].(*discoveredPCP)
			v6 := clients[3].(*discoveredPCP)
			v4.DiscoverRouters(r.DefaultRouterFallback)
			select {
			case <-d.Changes():
			case <-time.After(time.Second):
				t.Fatal("cache completion not observed")
			}
			checkPCPServer(t, v4, request(), tc.wantV4, tc.failV4)
			req := request()
			req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")
			checkPCPServer(t, v6, req, tc.wantV6, false)
		})
	}
}

func dualStackGateways(t *testing.T, options DHCPOptions) (*Discovery, []r.Gateway) {
	t.Helper()
	d := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		return options, nil
	}})
	t.Cleanup(d.Close)
	return d, d.Gateways(dualStackDiscoverySnapshot(&networkstate.Observer{}), nil)
}

func checkPCPServer(t *testing.T, client *discoveredPCP, req r.Request, want string, fail bool) {
	t.Helper()
	var used []netip.Addr
	client.fallback.Exchange = func(_ context.Context, local netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
		used = append(used, server.Addr())
		if fail {
			return nil, r.ErrUnavailable
		}
		response := pcpResponse(body)
		if local.Is6() {
			ip := local.As16()
			copy(response[44:60], ip[:])
		}
		return response, nil
	}
	err := client.Create(t.Context(), req).Err
	if (err != nil) != fail || !slices.Equal(used, []netip.Addr{netip.MustParseAddr(want)}) {
		t.Fatalf("servers = %v, err = %v, want only %s, failure = %t", used, err, want, fail)
	}
}

func TestDiscoveryChangeDuringDefaultRouterProbe(t *testing.T) {
	v6 := netip.MustParseAddr("2001:4860::1").As16()
	mapped := netip.MustParseAddr("192.168.1.9").As16()
	for _, tc := range []struct {
		name    string
		option  []byte
		want    []string
		windows int
	}{
		{"other family keeps fallback progress", v6[:], []string{"192.168.1.1", "192.168.1.1", "NAT-PMP"}, 1},
		{"new IPv4 server gets a chance", mapped[:], []string{"192.168.1.1", "192.168.1.1", "192.168.1.9", "192.168.1.9", "NAT-PMP"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, gateways := dualStackGateways(t, DHCPOptions{V6: [][]byte{tc.option}})
				a := r.New(r.Config{Gateways: gateways[:2]})
				defer a.Close(t.Context())
				var attempts []string
				gateways[0].(*discoveredPCP).fallback.Exchange = func(ctx context.Context, _ netip.Addr, server netip.AddrPort, _ []byte) ([]byte, error) {
					attempts = append(attempts, server.Addr().String())
					if len(attempts) == 1 {
						// Deliver the catalog change while the first attempt is still live.
						select {
						case changed := <-d.Changes():
							a.RefreshUnavailable(changed)
						case <-ctx.Done():
							t.Error("missing discovery change")
						}
					}
					<-ctx.Done()
					return nil, ctx.Err()
				}
				gateways[1].(*NATPMP).Exchange = func(_ context.Context, _ netip.Addr, _ netip.AddrPort, body []byte) ([]byte, error) {
					if len(body) == 2 {
						attempts = append(attempts, "NAT-PMP")
					}
					return pmpResponse(body), nil
				}
				if err := a.SetDemand(r.Demand{ID: "download", Endpoint: request().Endpoint, Content: true, Until: time.Now().Add(r.DefaultDemandTTL)}); err != nil {
					t.Fatal(err)
				}
				a.Reconcile(t.Context(), nil)
				time.Sleep(r.DefaultHeadStart)
				start := time.Now()
				for range tc.windows + 1 {
					if !a.Reconcile(t.Context(), nil).FallbackPending {
						break
					}
				}
				if !slices.Equal(attempts, tc.want) || len(a.Facts()) != 1 {
					t.Fatalf("attempts = %v, want %v and a usable lease", attempts, tc.want)
				}
				wantDelay := time.Duration(tc.windows) * r.DefaultOperationTimeout
				if elapsed := time.Since(start); elapsed != wantDelay {
					t.Fatalf("NAT-PMP fallback after %s, want %s", elapsed, wantDelay)
				}
			})
		})
	}
}
