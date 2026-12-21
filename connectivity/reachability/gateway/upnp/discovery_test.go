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
		client := &Auto{Gateway: route.gateway, Egress: route.egress, ControlLocal: route.local,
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
		go func() { err := client.Create(leader, request()).Err; first <- err }()
		synctest.Wait()
		followers := make(chan error, 2)
		for _, proto := range []r.Protocol{r.TCP, r.UDP} {
			go func() {
				req := request()
				req.Endpoint.Protocol = proto
				leaseResult := client.Create(t.Context(), req)
				lease, err := leaseResult.Lease, leaseResult.Err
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
		route := testUPnPRoute()
		v6 := netip.MustParseAddr("2606:4700::1")
		var cache upnpCache
		first, second := make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		discover := func(ctx context.Context, _ upnpRoute, publish func([]Service) bool) error {
			calls.Add(1)
			<-first
			if publish([]Service{service(WANIPv1)}) {
				return errors.New("stopped after v1")
			}
			select {
			case <-second:
				publish([]Service{service(WANIPv2), service(WANIPv6Firewall)})
			case <-ctx.Done():
				return ctx.Err()
			}
			return nil
		}
		done := make(chan string, 2)
		for _, addr := range []netip.Addr{route.local, v6} {
			go func() {
				firstService, err := confirmFirstService(t.Context(), &cache, route, addr, discover)
				if err != nil || firstService.Type == "" {
					done <- "missing"
					return
				}
				done <- firstService.Type
			}()
		}
		synctest.Wait()
		close(first)
		if got := <-done; got != WANIPv1 {
			t.Fatal(got)
		}
		close(second)
		if got := <-done; got != WANIPv6Firewall {
			t.Fatal(got)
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
			publish([]Service{service(WANIPv2), service(WANIPv6Firewall)})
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
