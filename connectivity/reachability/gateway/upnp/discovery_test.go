package upnp

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	r "github.com/windshare/windshare/connectivity/reachability"
)

func TestAutoUPnPConcurrentEndpointsShareOnlyDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := testUPnPRoute()
		var discovers, writes, deletes atomic.Int32
		unblock := make(chan struct{})
		client := &Auto{Gateway: route.gateway, Egress: route.egress, DiscoveryLocal: route.local,
			discover: func(ctx context.Context, got upnpRoute, publish func([]Service) bool) error {
				discovers.Add(1)
				if got != route {
					return errors.New("unexpected route")
				}
				select {
				case <-unblock:
				case <-ctx.Done():
					return ctx.Err()
				}
				publish([]Service{service(WANIPv1)})
				return nil
			},
			HTTP: func(req *http.Request) (*http.Response, error) {
				switch action := req.Header.Get("SOAPAction"); {
				case strings.Contains(action, "GetExternalIPAddress"):
					return soapReply(req, "<NewExternalIPAddress>8.8.8.8</NewExternalIPAddress>"), nil
				case strings.Contains(action, "AddPortMapping"):
					writes.Add(1)
				case strings.Contains(action, "GetSpecificPortMappingEntry"):
					return installedMapping("120"), nil
				case strings.Contains(action, "DeletePortMapping"):
					deletes.Add(1)
				}
				return soapReply(req, ""), nil
			},
		}
		leader, cancel := context.WithCancel(t.Context())
		first := make(chan error, 1)
		go func() { _, err := client.Create(leader, request()); first <- err }()
		synctest.Wait()
		followers := make(chan error, 2)
		for _, proto := range []r.Protocol{r.TCP, r.UDP} {
			go func() {
				req := request()
				req.Endpoint.Protocol = proto
				lease, err := client.Create(t.Context(), req)
				if err == nil {
					err = client.Delete(t.Context(), req, lease)
				}
				followers <- err
			}()
		}
		synctest.Wait()
		cancel()
		if err := <-first; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		close(unblock)
		for range 2 {
			if err := <-followers; err != nil {
				t.Fatal(err)
			}
		}
		if discovers.Load() != 1 || writes.Load() != 2 || deletes.Load() != 2 {
			t.Fatal(discovers.Load(), writes.Load(), deletes.Load())
		}
	})
}

func confirmFirstService(ctx context.Context, cache *upnpCache, route upnpRoute, local netip.Addr, discover upnpDiscover) (Service, error) {
	candidates, err := cache.open(route, local, r.UDP)
	if err != nil {
		return Service{}, err
	}
	defer candidates.close()
	if candidates.cached.valid(time.Now()) {
		return candidates.cached.service, nil
	}
	for {
		first, changed, err := candidates.poll(ctx, discover)
		if err != nil {
			return Service{}, err
		}
		if changed == nil {
			candidates.confirm(first)
			return first, nil
		}
		select {
		case <-ctx.Done():
			return Service{}, ctx.Err()
		case <-changed:
		}
	}
}

func TestUPnPCachePartialDescriptions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := firewallRoute()
		v6 := netip.MustParseAddr("2606:4700::1")
		var cache upnpCache
		first, second := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		discover := func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
			calls.Add(1)
			<-first
			if publish([]Service{ipv6Service(WANIPv1)}) {
				return errors.New("stopped after inapplicable service")
			}
			select {
			case <-second:
				publish([]Service{ipv6Service(WANIPv6Firewall)})
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		done := make(chan string, 2)
		for range 2 {
			go func() {
				firstService, err := confirmFirstService(t.Context(), &cache, route, v6, discover)
				if err != nil || firstService.Type == "" {
					done <- "missing"
					return
				}
				done <- firstService.Type
			}()
		}
		synctest.Wait()
		close(first)
		synctest.Wait()
		select {
		case got := <-done:
			t.Fatalf("settled on inapplicable description: %s", got)
		default:
		}
		close(second)
		for range 2 {
			if got := <-done; got != WANIPv6Firewall {
				t.Fatal(got)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("duplicated discovery")
		}
	})
}

func TestUPnPCacheExpiryAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		route := testUPnPRoute()
		var calls atomic.Int32
		missing := errors.New("no IGD")
		discover := func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
			if calls.Add(1) == 1 {
				return missing
			}
			publish([]Service{service(WANIPv2)})
			return nil
		}
		check := func(key upnpRoute, want int32, wantErr error) {
			t.Helper()
			firstService, err := confirmFirstService(t.Context(), &cache, key, key.local, discover)
			if !errors.Is(err, wantErr) || err == nil && firstService.Type == "" || calls.Load() != want {
				t.Fatal(key, firstService, err, calls.Load(), want)
			}
		}
		check(route, 1, missing)
		check(route, 2, nil)
		check(route, 2, nil)
		time.Sleep(upnpServiceTTL)
		check(route, 3, nil)
		next := route
		next.generation++
		check(next, 4, nil)
		next.egress = "8"
		check(next, 5, nil)
		next.gateway = netip.MustParseAddr("192.168.1.3")
		check(next, 6, nil)
		next.local = netip.MustParseAddr("192.168.1.4")
		check(next, 7, nil)
	})
}

func TestUPnPCacheRecoveryPreservesNewerService(t *testing.T) {
	var cache upnpCache
	route := testUPnPRoute()
	open := func() *upnpCandidates {
		t.Helper()
		candidates, err := cache.open(route, route.local, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(candidates.close)
		return candidates
	}
	original, replacement := service(WANIPv1), service(WANIPv2)
	open().confirm(original)
	retrying, sibling := open(), open()
	retrying.invalidateCached(original)
	sibling.confirm(replacement)
	retrying.confirm(original)
	if got := open().cached.service; got != replacement {
		t.Fatal("late retry replaced the newer service", got)
	}
}

func TestUPnPCacheRetiresLastWaiterAndRejectsLateReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		route := testUPnPRoute()
		ctx, cancel := context.WithCancel(t.Context())
		old := make(chan error, 1)
		retired, release := make(chan struct{}), make(chan struct{})
		go func() {
			_, err := confirmFirstService(ctx, &cache, route, route.local, func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
				<-ctx.Done()
				close(retired)
				<-release
				publish([]Service{service(WANIPv1)})
				return nil
			})
			old <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-old; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		<-retired
		discover := func(_ context.Context, _ upnpRoute, publish func([]Service) bool) error {
			publish([]Service{service(WANIPv2)})
			return nil
		}
		for i := range 2 {
			s, err := confirmFirstService(t.Context(), &cache, route, route.local, discover)
			if err != nil || s.Type != WANIPv2 {
				t.Fatal(s, err)
			}
			if i == 0 {
				close(release)
				synctest.Wait()
			}
		}
	})
}

func TestUPnPCacheEvictsIdleExpiredAndOldestSameGenerationEntries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var cache upnpCache
		routeFor := func(octet byte) upnpRoute {
			return upnpRoute{
				generation: 1,
				egress:     "7",
				gateway:    netip.MustParseAddr("192.168.1.1"),
				local:      netip.AddrFrom4([4]byte{192, 168, 1, octet}),
			}
		}
		// Fill capacity with a mix of unexpired confirmed services and idle
		// terminal-only (expired) entries in the same generation.
		for i := range maxRouteCacheEntries {
			route := routeFor(byte(10 + i))
			if i == 1 || i == 2 {
				req := request()
				req.Endpoint.Local = netip.AddrPortFrom(route.local, 4000)
				cache.markTerminal(route, req)
				continue
			}
			candidates, err := cache.open(route, route.local, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			candidates.confirm(service(WANIPv1))
			candidates.close()
		}
		// Overflowing capacity must prefer the oldest expired idle entry (i=1)
		// over unexpired confirmed services (i=0).
		overflow1 := routeFor(100)
		c1, err := cache.open(overflow1, overflow1.local, r.UDP)
		if err != nil {
			t.Fatalf("eviction failed with idle expired entries present: %v", err)
		}
		c1.confirm(service(WANIPv1))
		c1.close()
		req1 := request()
		req1.Endpoint.Local = netip.AddrPortFrom(routeFor(11).local, 4000)
		req2 := request()
		req2.Endpoint.Local = netip.AddrPortFrom(routeFor(12).local, 4000)
		if cache.isTerminal(routeFor(11), req1) {
			t.Fatal("oldest expired terminal entry was not evicted first")
		}
		if !cache.isTerminal(routeFor(12), req2) {
			t.Fatal("newer expired terminal entry was evicted prematurely")
		}
		// Touching route 12 keeps route 10 (oldest valid) intact until route 12
		// is evicted next because expired idle entries beat valid ones.
		overflow2 := routeFor(101)
		c2, err := cache.open(overflow2, overflow2.local, r.UDP)
		if err != nil {
			t.Fatal(err)
		}
		c2.confirm(service(WANIPv1))
		c2.close()
		if cache.isTerminal(routeFor(12), req2) {
			t.Fatal("remaining expired terminal entry was not evicted before valid services")
		}
		// Once all entries are valid and idle, the oldest idle entry (route 10) is evicted.
		overflow3 := routeFor(102)
		c3, err := cache.open(overflow3, overflow3.local, r.UDP)
		if err != nil {
			t.Fatalf("eviction failed with idle valid entries present: %v", err)
		}
		c3.close()
		if _, exists := cache.entries[routeFor(10)]; exists {
			t.Fatal("oldest idle valid entry was not evicted")
		}

		// When every slot has an active user, capacity is strictly enforced.
		var busy upnpCache
		var held []*upnpCandidates
		for i := range maxRouteCacheEntries {
			route := routeFor(byte(200 + i))
			it, err := busy.open(route, route.local, r.UDP)
			if err != nil {
				t.Fatal(err)
			}
			held = append(held, it)
		}
		defer func() {
			for _, it := range held {
				it.close()
			}
		}()
		if _, err := busy.open(routeFor(250), routeFor(250).local, r.UDP); !errors.Is(err, r.ErrCapacity) {
			t.Fatalf("busy cache overflow err = %v, want ErrCapacity", err)
		}
	})
}
