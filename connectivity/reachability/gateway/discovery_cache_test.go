package gateway

import (
	"context"
	"net/netip"
	"sync"
	"testing"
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
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		once.Do(func() { close(started) })
		<-release
		return DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, nil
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
	lease, err := client.Create(context.Background(), request())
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
	lease, err = client.Create(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	if used[1].String() != "192.168.1.9" {
		t.Fatal("DHCP precedence", used)
	}
	lease, err = client.Renew(context.Background(), request(), lease)
	if err != nil {
		t.Fatal(err)
	}
	if err = client.Delete(context.Background(), request(), lease); err != nil {
		t.Fatal(err)
	}
	if used[2].String() != "192.168.1.9" || used[3].String() != "192.168.1.9" {
		t.Fatal("renewal changed server")
	}
	if _, err = client.Renew(context.Background(), request(), r.Lease{}); err == nil {
		t.Fatal("bad token")
	}
	if err = client.Delete(context.Background(), request(), r.Lease{}); err == nil {
		t.Fatal("bad token")
	}
	cached := discovery.lookup(client.key, client.address)
	cached.V4[0] = 0
	if discovery.lookup(client.key, client.address).V4[0] != 4 {
		t.Fatal("mutable cache")
	}
}
func TestDiscoveryRetirementAndWorkerBound(t *testing.T) {
	started := make(chan struct{}, MaxDHCPWorkers)
	release := make(chan struct{})
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		started <- struct{}{}
		<-release
		return DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, nil
	}})
	observer := networkstate.Observer{}
	first := discovery.Gateways(discoverySnapshot(&observer, 0), nil)[0].(*discoveredPCP)
	_ = discovery.lookup(first.key, first.address)
	<-started
	second := discovery.Gateways(discoverySnapshot(&observer, 1), nil)[0].(*discoveredPCP)
	_ = discovery.lookup(second.key, second.address)
	<-started
	third := discovery.Gateways(discoverySnapshot(&observer, 2), nil)[0].(*discoveredPCP)
	_ = discovery.lookup(third.key, third.address)
	discovery.mu.Lock()
	entries := len(discovery.entries)
	discovery.mu.Unlock()
	if entries != 0 {
		t.Fatal("cancelled blocking calls lost worker capacity")
	}
	discovery.Close()
	close(release)
	// Completion is synchronized through the source capacity rather than sleeping.
	deadline := time.After(time.Second)
	for range MaxDHCPWorkers {
		select {
		case platformDHCPWorkers <- struct{}{}:
		case <-deadline:
			t.Fatal("worker did not finish")
		}
	}
	for range MaxDHCPWorkers {
		<-platformDHCPWorkers
	}
	select {
	case <-discovery.Changes():
		t.Fatal("stale generation published DHCP")
	default:
	}
	if options := discovery.lookup(first.key, first.address); len(options.V4) != 0 {
		t.Fatal("closed discovery")
	}
}
func TestDiscoveryUnavailableDoesNotNotifyAndIPv6Grouping(t *testing.T) {
	done := make(chan struct{})
	discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
		defer close(done)
		return DHCPOptions{}, r.ErrUnavailable
	}})
	observer := networkstate.Observer{}
	client := discovery.Gateways(discoverySnapshot(&observer, 0), nil)[0].(*discoveredPCP)
	_ = discovery.lookup(client.key, client.address)
	<-done
	discovery.Close()
	select {
	case <-discovery.Changes():
		t.Fatal("unavailable created catalog change")
	default:
	}
	if NewDiscovery(nil) == nil {
		t.Fatal("default source")
	}
	copied := cloneDHCP(DHCPOptions{V6: [][]byte{{1, 2}}})
	if len(copied.V6) != 1 {
		t.Fatal("copy")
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

func TestDiscoveryCrossFamilyDHCPFallback(t *testing.T) {
	v6Server := netip.MustParseAddr("2001:4860::1").As16()
	mappedV4Server := netip.MustParseAddr("192.168.1.9").As16()

	v4Req := request()
	v6Req := request()
	v6Req.Endpoint.Local = netip.MustParseAddrPort("[2606:4700::1]:4000")

	t.Run("ipv4_falls_back_when_dhcpv6_has_only_ipv6_servers", func(t *testing.T) {
		discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
			return DHCPOptions{V6: [][]byte{v6Server[:]}}, nil
		}})
		defer discovery.Close()

		observer := networkstate.Observer{}
		gateways := discovery.Gateways(dualStackDiscoverySnapshot(&observer), nil)
		var v4Client, v6Client *discoveredPCP
		for _, gw := range gateways {
			client, ok := gw.(*discoveredPCP)
			if !ok {
				continue
			}
			if client.fallback.Server.Addr().Is4() {
				v4Client = client
			} else {
				v6Client = client
			}
		}
		if v4Client == nil || v6Client == nil {
			t.Fatalf("missing dual-stack PCP clients: v4=%v v6=%v", v4Client, v6Client)
		}

		// Prime the async DHCP cache and wait for it to populate.
		_ = discovery.lookup(v4Client.key, v4Client.address)
		select {
		case <-discovery.Changes():
		case <-time.After(time.Second):
			t.Fatal("cache completion not observed")
		}

		var v4Used []netip.Addr
		v4Client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
			v4Used = append(v4Used, server.Addr())
			return pcpResponse(body), nil
		}
		if _, err := v4Client.Create(context.Background(), v4Req); err != nil {
			t.Fatalf("IPv4 Create failed when DHCPv6 had only IPv6 servers: %v", err)
		}
		if len(v4Used) != 1 || v4Used[0].String() != "192.168.1.1" {
			t.Fatalf("IPv4 servers tried = %v, want [192.168.1.1]", v4Used)
		}

		var v6Used []netip.Addr
		v6Client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
			v6Used = append(v6Used, server.Addr())
			response := pcpResponse(body)
			ip := v6Req.Endpoint.Local.Addr().As16()
			copy(response[44:60], ip[:])
			return response, nil
		}
		if _, err := v6Client.Create(context.Background(), v6Req); err != nil {
			t.Fatalf("IPv6 Create failed: %v", err)
		}
		if len(v6Used) != 1 || v6Used[0].String() != "2001:4860::1" {
			t.Fatalf("IPv6 servers tried = %v, want [2001:4860::1]", v6Used)
		}
	})

	t.Run("ipv6_falls_back_when_dhcpv6_has_only_ipv4_mapped_servers", func(t *testing.T) {
		discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
			return DHCPOptions{V6: [][]byte{mappedV4Server[:]}}, nil
		}})
		defer discovery.Close()

		observer := networkstate.Observer{}
		gateways := discovery.Gateways(dualStackDiscoverySnapshot(&observer), nil)
		var v4Client, v6Client *discoveredPCP
		for _, gw := range gateways {
			client, ok := gw.(*discoveredPCP)
			if !ok {
				continue
			}
			if client.fallback.Server.Addr().Is4() {
				v4Client = client
			} else {
				v6Client = client
			}
		}

		_ = discovery.lookup(v4Client.key, v4Client.address)
		select {
		case <-discovery.Changes():
		case <-time.After(time.Second):
			t.Fatal("cache completion not observed")
		}

		var v6Used []netip.Addr
		v6Client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
			v6Used = append(v6Used, server.Addr())
			response := pcpResponse(body)
			ip := v6Req.Endpoint.Local.Addr().As16()
			copy(response[44:60], ip[:])
			return response, nil
		}
		if _, err := v6Client.Create(context.Background(), v6Req); err != nil {
			t.Fatalf("IPv6 Create failed when DHCPv6 had only IPv4-mapped servers: %v", err)
		}
		if len(v6Used) != 1 || v6Used[0].String() != "fe80::1%7" {
			t.Fatalf("IPv6 servers tried = %v, want [fe80::1%%7]", v6Used)
		}

		// IPv4 still honors the unmapped IPv4-mapped DHCPv6 server over default router.
		var v4Used []netip.Addr
		v4Client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, body []byte) ([]byte, error) {
			v4Used = append(v4Used, server.Addr())
			return pcpResponse(body), nil
		}
		if _, err := v4Client.Create(context.Background(), v4Req); err != nil {
			t.Fatalf("IPv4 Create failed: %v", err)
		}
		if len(v4Used) != 1 || v4Used[0].String() != "192.168.1.9" {
			t.Fatalf("IPv4 servers tried = %v, want [192.168.1.9]", v4Used)
		}
	})

	t.Run("same_family_dhcp_failure_does_not_fall_back_to_default_router", func(t *testing.T) {
		discovery := NewDiscovery(fakeDHCPSource{acquire: func(context.Context, networkstate.Address) (DHCPOptions, error) {
			return DHCPOptions{V4: []byte{4, 192, 168, 1, 9}}, nil
		}})
		defer discovery.Close()

		observer := networkstate.Observer{}
		client := discovery.Gateways(dualStackDiscoverySnapshot(&observer), nil)[0].(*discoveredPCP)
		_ = discovery.lookup(client.key, client.address)
		select {
		case <-discovery.Changes():
		case <-time.After(time.Second):
			t.Fatal("cache completion not observed")
		}

		var used []netip.Addr
		client.fallback.Exchange = func(_ context.Context, _ netip.Addr, server netip.AddrPort, _ []byte) ([]byte, error) {
			used = append(used, server.Addr())
			return nil, r.ErrUnavailable
		}
		if _, err := client.Create(context.Background(), v4Req); err == nil {
			t.Fatal("expected failure when DHCP-provided same-family server is unavailable")
		}
		if len(used) != 1 || used[0].String() != "192.168.1.9" {
			t.Fatalf("servers tried = %v, want [192.168.1.9]", used)
		}
	})
}
